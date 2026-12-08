package x64

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/arch/arm64/arm64asm"
)

// TestOrderedAccesses makes code for random programs on a CPU among
// several, in the order of x86-64 (OrderTSO), and looks at each of its
// accesses to a guest's page (orderCheck): each has to acquire or release,
// be one of the atomics that do both, or have the barrier that orders it.
// The programs run as TestRandomPrograms runs them, against the
// interpreter, with LDAPR or LDAR and with or without FEAT_LSE2, as far
// as the host has them.
func TestOrderedAccesses(t *testing.T) {
	defer func(s bool, o Ordering, lrcpc, lse2 bool) {
		shareAll, Order, hostLRCPC, hostLSE2 = s, o, lrcpc, lse2
	}(shareAll, Order, hostLRCPC, hostLSE2)
	shareAll, Order = true, OrderTSO
	programs := uint64(2000)
	if testing.Short() {
		programs = 500
	}
	type features struct{ lrcpc, lse2 bool }
	seen := map[features]bool{}
	for _, f := range []features{{hostLRCPC, hostLSE2}, {false, hostLSE2}, {hostLRCPC, false}, {false, false}} {
		if seen[f] {
			continue
		}
		seen[f] = true
		hostLRCPC, hostLSE2 = f.lrcpc, f.lse2
		for _, gen := range []struct {
			name string
			code func(seed, at uint64, count int) *randomProgram
		}{{"general", randomCode}, {"vex", randomVEXCode}} {
			name := fmt.Sprintf("%s/lrcpc=%v/lse2=%v", gen.name, f.lrcpc, f.lse2)
			t.Run(name, func(t *testing.T) {
				check := orderedPrograms(t, programs, gen.code)
				for _, p := range check.problems {
					t.Error(p)
				}
			})
		}
	}
}

// TestOrderedEVEX is TestOrderedAccesses for the cases of the EVEX oracle
// (TestEVEXTranslated), which run on the engine alone.
func TestOrderedEVEX(t *testing.T) {
	withV4(t)
	defer func(s bool, o Ordering) { shareAll, Order = s, o }(shareAll, Order)
	shareAll, Order = true, OrderTSO
	count := 4000
	if testing.Short() {
		count = 1000
	}
	c, m, r := newEVEXCPU()
	defer c.Close()
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	var check orderCheck
	e := c.eng
	from, resets := e.stubs, e.resets
	words := 0
	cases := evexCases(evexSeed(), count)
	for k := range cases {
		evexRun(c, m, r, &cases[k])
		if e.resets != resets {
			from, resets = e.stubs, e.resets
		}
		check.scan(e.code[from:e.pos])
		words += (e.pos - from) / 4
		from = e.pos
	}
	t.Logf("%d words of code, %d accesses to the guest's pages: %d acquire or release, %d atomic, %d with a barrier",
		words, check.accesses, check.ordered, check.atomic, check.fenced)
	for _, p := range check.problems {
		t.Error(p)
	}
}

// TestOrderCheck has orderCheck look at code that is not ordered as
// x86-64's is: of OrderScalar, whose vectors have no barriers, and of
// OrderRelaxed, which has none at all. It has to find that.
func TestOrderCheck(t *testing.T) {
	defer func(s bool, o Ordering) { shareAll, Order = s, o }(shareAll, Order)
	shareAll = true
	for _, c := range []struct {
		order Ordering
		gen   func(seed, at uint64, count int) *randomProgram
	}{{OrderScalar, randomVEXCode}, {OrderRelaxed, randomCode}} {
		Order = c.order
		if check := orderedPrograms(t, 100, c.gen); len(check.problems) == 0 {
			t.Errorf("ordering %d: the check found nothing", c.order)
		}
	}
}

// orderedPrograms runs programs that gen makes, and has an orderCheck look
// at the code that they had made. A program that does not do what the
// interpreter does is an error.
func orderedPrograms(t *testing.T, programs uint64, gen func(seed, at uint64, count int) *randomProgram) *orderCheck {
	pair := newRandomPair(t)
	defer func() { pair.close() }()
	var check orderCheck
	from, resets := 0, uint64(0)
	words := 0
	for seed := uint64(1); seed <= programs && len(check.problems) < 8; seed++ {
		if seed%64 == 0 {
			pair.close()
			pair = newRandomPair(t)
			from, resets = 0, 0
		}
		code, problem := randomRun(pair, seed, gen)
		if problem != "" {
			t.Errorf("seed %d: %s\n%s", seed, problem, code.listing())
		}
		e := pair.c[1].eng
		if e.resets != resets || from < e.stubs {
			from, resets = e.stubs, e.resets
		}
		before := len(check.problems)
		check.scan(e.code[from:e.pos])
		words += (e.pos - from) / 4
		from = e.pos
		for i := before; i < len(check.problems); i++ {
			check.problems[i] = fmt.Sprintf("seed %d: %s\n%s", seed, check.problems[i], code.listing())
		}
	}
	t.Logf("%d words of code, %d accesses to the guest's pages: %d acquire or release, %d atomic, %d with a barrier, %d of strings",
		words, check.accesses, check.ordered, check.atomic, check.fenced, check.strings)
	if check.accesses == 0 {
		t.Error("no access to the guest's pages")
	}
	return &check
}

// An orderCheck goes through translated code in the order it is in, and
// keeps what has not been ordered yet: where a plain load of a guest's
// page is that no barrier has followed, and where a store is that no
// barrier has followed, so that a plain store after it could pass it. An
// access to a guest's page is one at hOff from a page (LDR X, [hB, hOff]),
// or at a register that has an address of a guest's page: one that an
// addition of hOff gave it, and nothing changed since. The plain loads of
// a vector or the plain stores of one may be several in a row: the barrier
// is after the last load, or before the first store. The strings of a
// repeated MOVS or STOS are accesses that write their address back, and a
// full barrier is before and after them.
type orderCheck struct {
	guest [32]bool
	// load and store: where the plain load and the store are (-1: none);
	// loads and stores: whether more of the same may still follow.
	load, store   int
	loads, stores bool
	str           int // an access of a string since the last full barrier
	at            int
	code          []byte
	problems      []string

	accesses, ordered, atomic, fenced, strings int
}

func (c *orderCheck) scan(code []byte) {
	c.code, c.load, c.store, c.str = code, -1, -1, -1
	c.loads, c.stores = false, false
	c.guest = [32]bool{}
	for c.at = 0; c.at+4 <= len(code); c.at += 4 {
		c.word(binary.LittleEndian.Uint32(code[c.at:]))
	}
}

func (c *orderCheck) problem(format string, args ...any) {
	if len(c.problems) >= 8 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, format, args...)
	for at := max(c.at-4*16, 0); at < min(c.at+4*6, len(c.code)); at += 4 {
		w := binary.LittleEndian.Uint32(c.code[at:])
		mark := "  "
		if at == c.at {
			mark = "=>"
		}
		text := "?"
		if inst, err := arm64asm.Decode(c.code[at : at+4]); err == nil {
			text = arm64asm.GNUSyntax(inst)
		}
		fmt.Fprintf(&b, "\n%s %6x: %08x  %s", mark, at, w, text)
	}
	c.problems = append(c.problems, b.String())
}

// A hostAccess is what an instruction of the host's does to memory.
type hostAccess struct {
	load, store bool
	ordered     bool // LDAPR, LDAR, STLR
	atomic      bool // an atomic that acquires and releases: a full barrier
	back        bool // writes its address back
	base, index int  // index: -1 if none
	writes      [2]int
}

func (c *orderCheck) word(w uint32) {
	if w&0xfffff0ff == 0xd50330bf { // DMB
		switch w >> 8 & 15 {
		case 0xb, 0xf: // ISH, SY
			c.load, c.store, c.str = -1, -1, -1
		case 0x9: // ISHLD
			c.load = -1
		case 0xa: // ISHST
			c.store = -1
		}
		return
	}
	if isBranch(w) {
		if c.load >= 0 {
			c.problem("a branch, and a plain load before it has no barrier")
		}
		c.loads, c.stores = false, false
	}
	if a, ok := decodeAccess(w); ok && (a.index == hOff || a.base >= 0 && c.guest[a.base]) {
		c.accesses++
		c.guestAccess(a)
	}
	for _, r := range gprWrites(w) {
		if r == hOff {
			c.loads, c.stores = false, false
		}
		c.guest[r] = false
	}
	// ADD Xd, Xn, Xm with hOff: an address in a guest's page.
	if w&0xff20fc00 == 0x8b000000 && (w>>16&31 == hOff || w>>5&31 == hOff) {
		c.guest[w&31] = true
	}
}

func (c *orderCheck) guestAccess(a hostAccess) {
	switch {
	case a.atomic:
		c.atomic++
		c.load, c.store = -1, -1
	case a.back:
		c.strings++
		if c.load >= 0 || c.store >= 0 {
			c.problem("an access of a string, and an access before it has no barrier")
		}
		c.str = c.at
	case c.str >= 0:
		c.problem("an access after the strings at %#x, and no barrier between", c.str)
	case a.load && a.ordered:
		c.ordered++
		if c.load >= 0 {
			c.problem("a load that acquires, and a plain load before it has no barrier")
		}
		c.loads = false
	case a.load:
		c.fenced++
		if c.load >= 0 && !c.loads {
			c.problem("a plain load, and a plain load before it has no barrier")
		}
		c.load, c.loads = c.at, true
	case a.ordered:
		c.ordered++
		c.store, c.stores = c.at, false
	default:
		c.fenced++
		if c.load >= 0 {
			c.problem("a plain store, and a plain load before it has no barrier")
		}
		if c.store >= 0 && !c.stores {
			c.problem("a plain store, and the store at %#x has no barrier after it", c.store)
		}
		c.store, c.stores = c.at, true
	}
}

func isBranch(w uint32) bool {
	return w&0x7c000000 == 0x14000000 || // B, BL
		w&0xff000010 == 0x54000000 || // B.cond
		w&0x7e000000 == 0x34000000 || // CBZ, CBNZ
		w&0x7e000000 == 0x36000000 || // TBZ, TBNZ
		w&0xfe000000 == 0xd6000000 // BR, BLR, RET
}

// decodeAccess says what w does to memory, if it is one of the host's
// loads or stores.
func decodeAccess(w uint32) (a hostAccess, ok bool) {
	rt, rn, rm := int(w&31), int(w>>5&31), int(w>>16&31)
	a.index, a.base, a.writes = -1, rn, [2]int{-1, -1}
	gpr := w>>26&1 == 0
	switch {
	case w&0x3ffffc00 == 0x38bfc000: // LDAPR
		a.load, a.ordered = true, true
		a.writes[0] = rt
	case w&0x3f000000 == 0x08000000: // exclusive, ordered and compare and swap
		o2, l, o1, o0 := w>>23&1, w>>22&1, w>>21&1, w>>15&1
		switch {
		case o2 == 1 && o1 == 0: // LDAR, STLR, and LDLAR, STLLR without o0
			a.load, a.store, a.ordered = l == 1, l == 0, o0 == 1
			if l == 1 {
				a.writes[0] = rt
			}
		case o2 == 1 && o1 == 1: // CAS
			a.load, a.store, a.atomic = true, true, l == 1 && o0 == 1
			a.writes[0] = rm
		default: // exclusives
			a.load, a.store = l == 1, l == 0
			a.writes[0] = rt
			if l == 0 {
				a.writes[0] = rm
			}
		}
	case w&0x3b200c00 == 0x38200000 && gpr: // the atomics of FEAT_LSE
		a.load, a.store, a.atomic = true, true, w>>23&1 == 1 && w>>22&1 == 1
		a.writes[0] = rt
	case w&0x3b000000 == 0x39000000, w&0x3b200c00 == 0x38200800, w&0x3b200000 == 0x38000000:
		opc, size := w>>22&3, w>>30
		if gpr && size == 3 && opc == 2 {
			return a, false // PRFM
		}
		if w&0x3b200c00 == 0x38200800 {
			a.index = rm
		}
		if w&0x3b200000 == 0x38000000 {
			idx := w >> 10 & 3
			a.back = idx == 1 || idx == 3
		}
		a.load = opc != 0
		if !gpr {
			a.load = opc&1 == 1
		}
		a.store = !a.load
		if a.load && gpr {
			a.writes[0] = rt
		}
	case w&0x3a000000 == 0x28000000: // pairs
		a.load, a.store = w>>22&1 == 1, w>>22&1 == 0
		mode := w >> 23 & 3
		a.back = mode == 1 || mode == 3
		if a.load && gpr {
			a.writes = [2]int{rt, int(w >> 10 & 31)}
		}
	case w&0xbe800000 == 0x0c000000, w&0xbe800000 == 0x0c800000: // LD1, ST1 and their kin
		a.load, a.store = w>>22&1 == 1, w>>22&1 == 0
		a.back = w>>23&1 == 1
	default:
		return a, false
	}
	return a, true
}

// gprWrites gives the general registers that w writes, or may: all but
// the base that an access writes back, which still has a guest's address.
func gprWrites(w uint32) []int {
	rd := int(w & 31)
	switch {
	case w&0x1c000000 == 0x10000000, w&0x0e000000 == 0x0a000000: // data processing
		return []int{rd}
	case w&0x7c000000 == 0x14000000: // B, BL
		if w>>31 == 1 {
			return []int{30}
		}
	case w&0xfffffc1f == 0xd63f0000: // BLR
		return []int{30}
	case w&0xfff00000 == 0xd5300000: // MRS
		return []int{rd}
	case w&0x5f20fc00 == 0x1e200000: // between floating point and integers
		switch w >> 16 & 7 {
		case 0, 1, 4, 5, 6:
			return []int{rd}
		}
	case w&0x5f200000 == 0x1e000000 && w>>16&6 == 0: // FCVTZS, FCVTZU with a fixed point
		return []int{rd}
	case w&0x9fe08400 == 0x0e000400 && (w>>11&15 == 5 || w>>11&15 == 7): // SMOV, UMOV
		return []int{rd}
	}
	if a, ok := decodeAccess(w); ok {
		var r []int
		for _, x := range a.writes {
			if x >= 0 && x != 31 {
				r = append(r, x)
			}
		}
		return r
	}
	return nil
}
