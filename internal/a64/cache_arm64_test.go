package a64

import "testing"

// A call from a loose page can leave a return in the ring even though
// the caller has no entry in the jump cache.
func TestReturnAfterLooseCallerRemap(t *testing.T) {
	m := newMachine(t)
	m.mapPage(jitVA, pteR|pteX)
	m.code(jitVA, svc, ret)
	m.code(codeVA, movX9Jit, 0xd63f0120, 0xd2800020, svc) // blr x9, then mov x0, #1
	at := m.pteAt(codeVA)
	before := le.Uint64(m.ram[at:])
	old := m.phys(codeVA)
	keep := false
	m.e.Watch(func(page []byte) bool { return keep || &page[0] != &m.ram[old] }, nil, nil)
	m.start(codeVA)
	m.want("pc in callee", m.pc(), jitVA+4)
	if !m.e.views[old>>12].loose || !m.ringHas(codeVA+8) {
		t.Fatal("expected a return to the loose page in the ring")
	}
	m.e.Flush(dataVA, dataVA+0x1000)
	if !m.ringHas(codeVA + 8) {
		t.Fatal("flushing an unrelated data page discarded the return")
	}

	// While the callee is suspended, replace the page containing the caller.
	keep = true
	m.mapPage(codeVA, pteR|pteX)
	m.code(codeVA+8, 0xd28000a0, svc) // mov x0, #5
	m.e.Flush(codeVA, codeVA+0x1000)
	m.resume()
	m.want("x0 on return to the new page", m.reg(0), 5)

	// The first return must not have linked the original caller to the
	// new page. Restore the old mapping and call again.
	le.PutUint64(m.ram[at:], before)
	m.e.Flush(codeVA, codeVA+0x1000)
	m.start(codeVA)
	m.want("pc in callee again", m.pc(), jitVA+4)
	m.resume()
	m.want("x0 on return to the original page", m.reg(0), 1)
}

func TestCodeSegmentAlignment(t *testing.T) {
	// An eighth of the cache is one byte past a word boundary.
	e, err := New(make([]byte, 4096), (1<<20)+8)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if e.cold%4 != 0 {
		t.Errorf("first cold instruction at unaligned offset %#x", e.cold)
	}
}

func TestSharedCodeFullAtBranchLimit(t *testing.T) {
	c, err := NewCode(2<<20, true)
	if err != nil {
		t.Fatal(err)
	}
	e := NewWith(make([]byte, 4096), c)
	defer e.Close()

	// Fill the first cold segment and four hot ones. A fifth hot segment
	// would put the active cold segment out of conditional branch range.
	c.cold = c.coldEnd
	for range 4 {
		if !c.reserve(blockRoom, stubRoom) {
			t.Fatal("ran out of segments during setup")
		}
		c.pos = c.hotEnd
	}
	if c.room() < c.spare() || c.fits() {
		t.Fatal("expected room above the reset threshold but no reachable pair of segments")
	}
	if e.roomy() || !c.Full() {
		t.Error("a shared cache that cannot accept another block must request a reset")
	}
}
