package a64

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
)

// The translations of SVE: each instruction runs on the random states of
// the oracle's groups, after instructions that set its predicate to what
// the block then knows or does not, through the translator with the
// reference for what it leaves and through the interpreter alone, which
// have to leave the same registers, predicates, flags, memory and event.

// sveTiers is a machine that translates and one that interprets, with the
// oracle's data window, a page after it that may be read, and none after
// that. The last two pages are not one after the other in memory.
type sveTiers struct {
	t      *testing.T
	tr, in *machine
}

func newSVETiers(t *testing.T) *sveTiers {
	p := &sveTiers{t: t, tr: newMachine(t), in: newMachine(t)}
	for _, m := range []*machine{p.tr, p.in} {
		m.mapPage(oracleData, pteR|pteW|pteD)
		m.mapPage(oracleData+4096, pteR|pteW|pteD)
		m.next += 4096
		m.mapPage(oracleData+8192, pteR)
		m.e.SetPGD(testPGD)
	}
	return p
}

// set gives m the state of c and the data window that c's seed makes.
func (p *sveTiers) set(m *machine, c *oracleCase) {
	regs := m.ram[testRegs:][:regsFrame]
	clear(regs)
	for g, x := range c.X {
		le.PutUint64(regs[8*g:], x)
	}
	le.PutUint64(regs[RegSP:], c.SP)
	le.PutUint32(regs[RegNZCV:], c.NZCV)
	le.PutUint32(regs[RegFPCR:], c.FPCR)
	le.PutUint32(regs[RegFPSR:], c.FPSR)
	for v := range c.V {
		copy(regs[RegV+16*v:], c.V[v][:])
	}
	for k := range c.P {
		le.PutUint16(regs[RegP+2*k:], c.P[k])
	}
	le.PutUint16(regs[RegFFR:], c.FFR)
	var window [3 * 4096]byte
	oracleFill(window[:], c.Seed)
	for k := range 3 {
		copy(m.ram[m.phys(oracleData+4096*uint64(k)):][:4096], window[4096*k:])
	}
}

// run runs code on both from the state of c and reports what differs.
func (p *sveTiers) run(c *oracleCase, code []uint32) string {
	for _, m := range []*machine{p.tr, p.in} {
		m.code(codeVA, code...)
		m.e.Flush(0, 0)
		p.set(m, c)
	}
	evTr := runTier(p.tr, true, SupportedISA)
	evIn := runTier(p.in, false, SupportedISA)
	var b bytes.Buffer
	if evTr != evIn {
		fmt.Fprintf(&b, " event %d, interpreter %d;", evTr, evIn)
	}
	if x, y := p.tr.ram[testCPU+CPUEvent:][:24], p.in.ram[testCPU+CPUEvent:][:24]; evTr != EvBudget && !bytes.Equal(x, y) {
		fmt.Fprintf(&b, " event record %x, interpreter %x;", x, y)
	}
	ra, rb := p.tr.ram[testRegs:][:regsFrame], p.in.ram[testRegs:][:regsFrame]
	for g := range 31 {
		if x, y := le.Uint64(ra[8*g:]), le.Uint64(rb[8*g:]); x != y {
			fmt.Fprintf(&b, " x%d %#x, interpreter %#x;", g, x, y)
		}
	}
	for _, w := range []struct {
		name string
		off  int
	}{{"sp", RegSP}, {"pc", RegPC}, {"nzcv", RegNZCV}, {"fpcr", RegFPCR}, {"fpsr", RegFPSR}, {"pstate", regPSTATE}} {
		if x, y := le.Uint32(ra[w.off:]), le.Uint32(rb[w.off:]); x != y {
			fmt.Fprintf(&b, " %s %#x, interpreter %#x;", w.name, x, y)
		}
	}
	for v := range 32 {
		if x, y := ra[RegV+16*v:][:16], rb[RegV+16*v:][:16]; !bytes.Equal(x, y) {
			fmt.Fprintf(&b, " z%d %x, interpreter %x;", v, x, y)
		}
	}
	for k := range 17 {
		if x, y := le.Uint16(ra[RegP+2*k:]), le.Uint16(rb[RegP+2*k:]); x != y {
			fmt.Fprintf(&b, " p%d %#x, interpreter %#x;", k, x, y)
		}
	}
	for k := range 3 {
		va := oracleData + 4096*uint64(k)
		if x, y := p.tr.ram[p.tr.phys(va):][:4096], p.in.ram[p.in.phys(va):][:4096]; !bytes.Equal(x, y) {
			fmt.Fprintf(&b, " memory at %#x;", va)
		}
	}
	return b.String()
}

// left is how many instructions the translating machine left to the
// reference so far.
func (p *sveTiers) left() (n uint64) {
	for _, v := range p.tr.e.Stats.Steps {
		n += v
	}
	return n
}

// Two writable guest pages on separate host pages are already in the TLB.
func TestSVEStoreAcrossSeparatePages(t *testing.T) {
	p := newSVETiers(t)
	const boundary = oracleData + 2*4096
	for _, m := range []*machine{p.tr, p.in} {
		pte := m.ram[m.pteAt(boundary):]
		le.PutUint64(pte, le.Uint64(pte)|pteW|pteD)
	}
	var c oracleCase
	c.X[0], c.X[1], c.X[2] = boundary-8, boundary-8, boundary
	for i := range c.V[0] {
		c.V[0][i] = byte(i + 1)
	}
	code := []uint32{
		0xf900003f, // str xzr, [x1]
		0xf900005f, // str xzr, [x2]
		0x2598e3e0, // ptrue p0.s
		0xe540e000, // st1w {z0.s}, p0, [x0]
		svc,
	}
	if d := p.run(&c, code); d != "" {
		t.Fatal(d)
	}
	if left := p.left(); left != 0 {
		t.Errorf("cross-page store left %d instructions to the interpreter", left)
	}
}

func TestSVEFADDAWithNEP(t *testing.T) {
	if hostHas.fp&IsaAFP == 0 {
		t.Skip("requires an ARM64 host with FEAT_AFP")
	}
	p := newSVETiers(t)
	for _, tc := range []struct {
		name      string
		predicate uint16
		sum       float32
	}{
		{"all lanes", 0x1111, 31},
		{"one lane", 0x0100, 9},
		{"no lanes", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c oracleCase
			c.FPCR = FpcrNEP
			c.P[0] = tc.predicate
			for i := range 4 {
				lane := float32(uint32(1) << i)
				le.PutUint32(c.V[0][4*i:], math.Float32bits(lane))
				le.PutUint32(c.V[1][4*i:], math.Float32bits(2*lane))
			}
			before := p.left()
			if d := p.run(&c, []uint32{0x65982020, svc}); d != "" { // fadda s0, p0, s0, z1.s
				t.Fatal(d)
			}
			if p.left() != before {
				t.Fatal("FADDA reached the interpreter")
			}
			var want [16]byte
			le.PutUint32(want[:], math.Float32bits(tc.sum))
			if got := p.tr.ram[testRegs+RegV:][:16]; !bytes.Equal(got, want[:]) {
				t.Errorf("result %x, want %x", got, want)
			}
		})
	}
}

func TestSVEFTSSELWithAH(t *testing.T) {
	if hostHas.fp&IsaAFP == 0 {
		t.Skip("requires an ARM64 host with FEAT_AFP")
	}
	p := newSVETiers(t)
	var c oracleCase
	c.FPCR = FpcrAH
	selectors := [4]uint32{2, 2, 2, 3}
	for i, bits := range []uint32{0x7fc00001, 0xff800001, 0x3f000000, 0x7fc00002} {
		le.PutUint32(c.V[1][4*i:], bits)
		le.PutUint32(c.V[2][4*i:], selectors[i])
	}
	// FTSSEL uses the interpreter. Execute it between translated instructions
	// to check the native tier preserves AH across the handoff.
	code := []uint32{
		0x91000400, // add x0, x0, #1
		0x04a2b020, // ftssel z0.s, z1.s, z2.s
		0x91000400, // add x0, x0, #1
		svc,
	}
	if d := p.run(&c, code); d != "" {
		t.Fatal(d)
	}
	if p.tr.e.Stats.Enters < 2 {
		t.Fatal("the native tier did not resume after FTSSEL")
	}
	for i, want := range []uint32{0x7fc00001, 0xff800001, 0xbf000000, 0xbf800000} {
		if got := le.Uint32(p.tr.ram[testRegs+RegV+4*i:]); got != want {
			t.Errorf("lane %d: %#08x, want %#08x", i, got, want)
		}
	}
}

// sveCases is how many cases each group of SVE runs.
func sveCases() int {
	if n, err := strconv.Atoi(os.Getenv("ROOMETTE_SVE_CASES")); err == nil {
		return n
	}
	if testing.Short() {
		return 200
	}
	return 1500
}

// sveWith makes the program of a case: the instruction after one that
// sets its governing predicate, or before another of its group, or before
// ADDS or ADD, which NZCV that it sets may go unseen past.
func sveWith(r *rand.Rand, w, other uint32) []uint32 {
	pg := w >> 10 & 7
	esz := uint32(r.IntN(4))
	switch r.IntN(9) {
	case 6:
		return []uint32{w, 0xab040062, svc} // adds x2, x3, x4
	case 7:
		return []uint32{w, 0x91000442, other, svc} // add x2, x2, #1
	case 0, 1:
		return []uint32{w, svc}
	case 2: // PTRUE pg.b
		return []uint32{0x2518e3e0 | pg, w, svc}
	case 3: // PTRUE pg.T with a pattern
		pat := []uint32{31, 31, 1, 3, 7, 29, 30, 9}[r.IntN(8)]
		return []uint32{0x2518e000 | esz<<22 | pat<<5 | pg, w, svc}
	case 4: // PFALSE pg
		return []uint32{0x2518e400 | pg, w, svc}
	case 5: // WHILELO pg.T, x0, x1
		return []uint32{0x25201c00 | esz<<22 | 1<<16 | pg, w, svc}
	}
	return []uint32{w, other, svc}
}

func TestSVEDifferential(t *testing.T) {
	p := newSVETiers(t)
	seed := uint64(os.Getpid())
	if n, err := strconv.ParseUint(os.Getenv("ROOMETTE_SVE_SEED"), 0, 64); err == nil {
		seed = n
	}
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewPCG(7, seed))
	if dump := os.Getenv("ROOMETTE_SVE_DUMP"); dump != "" {
		// Each block that the translator makes, as it makes it: a
		// translation that crashes the host leaves its code here.
		e := p.tr.e
		e.covers = func([]byte, int, int) {
			os.WriteFile(dump, e.code[e.stubs:e.pos], 0o644)
		}
	}
	n := sveCases()
	for _, g := range oracleGroups {
		if !g.sve {
			continue
		}
		failures, translated, cases := 0, 0, 0
		for range n {
			c := g.make(r)
			if r.IntN(3) == 0 {
				c.X[0], c.X[1] = uint64(r.IntN(20)), uint64(r.IntN(20))
			}
			if r.IntN(3) == 0 {
				// Predicates that are all true for elements of a
				// size, as the block's guard may expect them.
				for k := range c.P {
					c.P[k] |= []uint16{0xffff, 0x5555, 0x1111, 0x0101}[r.IntN(4)]
				}
			}
			other := g.make(r).Word
			code := sveWith(r, c.Word, other)
			if os.Getenv("ROOMETTE_SVE_TRACE") != "" {
				fmt.Fprintf(os.Stderr, "%s %08x %x\n", g.name, code, c.X[:])
			}
			before := p.left()
			if d := p.run(&c, code); d != "" {
				failures++
				if failures <= 10 {
					var dis []string
					for _, w := range code {
						dis = append(dis, fmt.Sprintf("%08x %s", w, disassemble(w)))
					}
					t.Errorf("%s: %q, fpcr %#x:%s", g.name, dis, c.FPCR, d)
				}
			}
			if len(code) == 2 {
				cases++
				if p.left() == before {
					translated++
				}
			}
		}
		t.Logf("%s: %d of %d alone translated", g.name, translated, cases)
	}
}

// TestSVESequences runs programs whose code depends on what the block
// knows from the instructions before: a predicate that its guard expects to
// be just all true, and code that sets NZCV or stores a predicate that an
// instruction after it makes needless, or does not.
func TestSVESequences(t *testing.T) {
	p := newSVETiers(t)
	seed := uint64(os.Getpid())
	if n, err := strconv.ParseUint(os.Getenv("ROOMETTE_SVE_SEED"), 0, 64); err == nil {
		seed = n
	}
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewPCG(8, seed))
	var gen func(*rand.Rand) oracleCase
	for _, g := range oracleGroups {
		if g.sve {
			gen = g.make
			break
		}
	}
	progs := [][]uint32{
		// The loop of the workload isum, after an ADD under P0.
		{0x048000c5, 0x24828c71, 0x04a30440, 0x05304002, 0x04912460, 0x04810440, 0x8b040021, 0x05314001, 0x05f23802, 0x25a00c20, 0x05f33800, 0x04c00841, 0x04c00401, svc},
		{0x24828c71, 0x2485ac81, svc},                                     // CMPGT, CMPEQ of the same predicate
		{0x048000c5, 0x24828c71, 0x05314001, 0x91000442, 0x25a00c20, svc}, // CMPGT, PUNPKHI to its predicate, ADD, WHILELO
		{0x048000c5, 0x24828c71, 0x05314001, 0x9a9f07e5, 0x25a00c20, svc}, // CSET before WHILELO
		{0x24828c71, 0x2550cc20, 0x2485ac81, svc},                         // PTEST between
		{0x65824c71, 0x65856c81, svc},                                     // FCMGT, FCMEQ
		{0x24828c71, 0x25044c21, 0x2485ac81, 0xab040062, svc},             // AND of the predicate, CMPEQ, ADDS
		{0x25201c25, 0x25600c35, 0x25e01436, 0x05a2c467, svc},             // WHILELO, WHILELS, WHILELE, SEL
		// Loads at X2, which may be in the two pages at the end of the
		// window, which are apart in memory, or past them, after loads
		// from each of the two, at X5 and X6, which put them in the
		// table of pages.
		{0xf94000aa, 0xf94000cb, 0xa5434040, 0xa4234441, 0xa4e0a842, svc},             // LD1W, LD1B, LD1H
		{0xf94000aa, 0xf94000cb, 0xa5e1ac43, 0xa4037044, 0xa5a35445, 0xa40fb846, svc}, // LD1D, LDFF1B, LD1SB, LD1B
	}
	patterns := []uint16{0xffff, 0x5555, 0x1111, 0x0101}
	for k, prog := range progs {
		failures := 0
		for range sveCases() {
			c := gen(r)
			if r.IntN(3) == 0 {
				c.X[0], c.X[1] = uint64(r.IntN(20)), uint64(r.IntN(20))
			}
			c.X[5], c.X[6] = oracleData+4096, oracleData+8192
			if r.IntN(2) == 0 {
				c.X[2], c.X[3] = oracleData+8192+uint64(r.IntN(48))-24, uint64(r.IntN(3))
				if r.IntN(4) == 0 {
					c.X[2] += 4096
				}
			}
			for q := range c.P {
				switch r.IntN(3) {
				case 0:
					c.P[q] = patterns[r.IntN(4)]
				case 1:
					c.P[q] = patterns[r.IntN(4)] | uint16(1)<<r.IntN(16)
				}
			}
			if d := p.run(&c, prog); d != "" {
				failures++
				if failures <= 5 {
					t.Errorf("program %d, predicates %04x:%s", k, c.P, d)
				}
			}
		}
	}
}

// A block that goes round to its own start may take a way out that was
// made before later code took more scratch registers: here the first
// round's load takes one for its mask, and the second, with a predicate
// that is all true, leaves by the way out of the block's first version.
// The guest's registers that the block does not name are its own after.
func TestSVEScratchRegistersAfterLoop(t *testing.T) {
	p := newSVETiers(t)
	var c oracleCase
	c.SP, c.X[2] = oracleData+0x800, oracleData+0x800
	c.P[6] = 0x0001
	for v := range c.V {
		for k := range c.V[v] {
			c.V[v][k] = byte(0x10*v + k + 1)
		}
	}
	// loop: ld1rw {z0.s}, p6/z, [x2]; ptrue p6.b; add x9, x9, #1; cmp x9, #2; b.lo loop; svc
	code := []uint32{0x8540d840, 0x2518e3e6, 0x91000529, 0xf100093f, 0x54ffff83, svc}
	if d := p.run(&c, code); d != "" {
		t.Errorf("translated code and the interpreter differ:%s", d)
	}
}
