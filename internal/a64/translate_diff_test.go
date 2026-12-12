//go:build arm64 || amd64

package a64

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
)

// TestTranslatorDifferential runs random programs on translated code and on
// the interpreter alone, and compares what each leaves: the registers, the
// flags, the vector registers, memory, the budget, and the event that ended
// the program with its details. The programs are mostly loads and stores
// of every size and addressing form, through bases that several accesses
// share, the stack pointer most of all, near the edges of pages, some of
// which may not be written or are not there, with calls, returns, loops and
// branches between them, from code that may run into a second page.
// ROOMETTE_DIFF_CASES sets the number of programs, ROOMETTE_DIFF_SEED the
// seed.
func TestTranslatorDifferential(t *testing.T) {
	if !Available() {
		t.Skip("no translator on this host")
	}
	n := 4000
	if testing.Short() {
		n = 500
	}
	if v, err := strconv.Atoi(os.Getenv("ROOMETTE_DIFF_CASES")); err == nil && v > 0 {
		n = v
	}
	seed := uint64(1)
	if v, err := strconv.ParseUint(os.Getenv("ROOMETTE_DIFF_SEED"), 0, 64); err == nil {
		seed = v
	}
	r := rand.New(rand.NewPCG(seed, 0x64696666))
	translated, interpreted := newDiffMachine(t), newDiffMachine(t)
	events := map[int]int{}
	for i := range n {
		p := genDiffProgram(r)
		got := translated.runProgram(p, true)
		want := interpreted.runProgram(p, false)
		events[want.event]++
		if diff := got.diff(want); diff != "" {
			t.Fatalf("program %d (seed %d) at %#x:\n%s\n%s", i, seed, p.start, diff, p.listing())
		}
	}
	t.Logf("events: %v; translated: %d blocks, %d misses, %d straddles", events, translated.e.Stats.Blocks, translated.e.Stats.Misses, translated.e.Stats.Straddles)
}

// A diffMachine is a machine whose memory is set up the same way for each
// program: two pages of code, data pages of which the third is read-only
// and the fourth not there, and two pages of stack.
type diffMachine struct {
	*machine
	pages []uint64 // the guest pages that are compared
}

func newDiffMachine(t *testing.T) *diffMachine {
	m := newMachine(t)
	m.mapPage(codeVA+0x1000, pteR|pteX)
	m.mapPage(dataVA+0x1000, pteR|pteW|pteD)
	m.mapPage(dataVA+0x2000, pteR)
	m.mapPage(stackVA-0x1000, pteR|pteW|pteD)
	m.e.SetPGD(testPGD)
	return &diffMachine{machine: m, pages: []uint64{dataVA, dataVA + 0x1000, dataVA + 0x2000, stackVA - 0x1000, stackVA}}
}

type diffProgram struct {
	start uint64
	code  []uint32
	regs  [31]uint64
	sp    uint64
	nzcv  uint32
	vregs [32 * 16]byte
	data  []byte // the contents of the compared pages
}

type diffResult struct {
	event   int
	details [24]byte
	regs    [31]uint64
	sp, pc  uint64
	nzcv    uint32
	vregs   [32 * 16]byte
	budget  uint64
	data    []byte
}

func (a *diffResult) diff(b *diffResult) string {
	var s bytes.Buffer
	if a.event != b.event || a.details != b.details {
		fmt.Fprintf(&s, "event %d %x, interpreted %d %x\n", a.event, a.details, b.event, b.details)
	}
	for i := range a.regs {
		if a.regs[i] != b.regs[i] {
			fmt.Fprintf(&s, "x%d = %#x, interpreted %#x\n", i, a.regs[i], b.regs[i])
		}
	}
	if a.sp != b.sp || a.pc != b.pc || a.nzcv != b.nzcv || a.budget != b.budget {
		fmt.Fprintf(&s, "sp %#x pc %#x nzcv %#x budget %d, interpreted sp %#x pc %#x nzcv %#x budget %d\n", a.sp, a.pc, a.nzcv, a.budget, b.sp, b.pc, b.nzcv, b.budget)
	}
	for i := range 32 {
		if !bytes.Equal(a.vregs[16*i:][:16], b.vregs[16*i:][:16]) {
			fmt.Fprintf(&s, "v%d = %x, interpreted %x\n", i, a.vregs[16*i:][:16], b.vregs[16*i:][:16])
		}
	}
	for i := range a.data {
		if a.data[i] != b.data[i] {
			fmt.Fprintf(&s, "memory differs from byte %#x of the compared pages on\n", i)
			break
		}
	}
	return s.String()
}

// runProgram sets the machine up for p and runs it, translated or on the
// interpreter alone.
func (m *diffMachine) runProgram(p *diffProgram, translated bool) *diffResult {
	m.e.PGD = testPGD
	for page := uint64(codeVA); page < codeVA+0x2000; page += 0x1000 {
		clear(m.ram[m.phys(page):][:0x1000])
	}
	at := p.start
	for _, w := range p.code {
		binary.LittleEndian.PutUint32(m.ram[m.phys(at):], w)
		at += 4
	}
	for i, page := range m.pages {
		copy(m.ram[m.phys(page):][:0x1000], p.data[0x1000*i:])
	}
	// The kernel flushes what it changed: here, everything.
	m.e.Flush(0, 0)
	regs := m.ram[testRegs:]
	for i, v := range p.regs {
		binary.LittleEndian.PutUint64(regs[8*i:], v)
	}
	binary.LittleEndian.PutUint64(regs[RegSP:], p.sp)
	binary.LittleEndian.PutUint64(regs[RegPC:], p.start)
	binary.LittleEndian.PutUint32(regs[RegNZCV:], p.nzcv)
	binary.LittleEndian.PutUint32(regs[RegFPCR:], 0)
	binary.LittleEndian.PutUint32(regs[RegFPSR:], 0)
	copy(regs[RegV:], p.vregs[:])
	c := m.ram[testCPU:]
	const budget = 1 << 20
	binary.LittleEndian.PutUint64(c[CPUBudget:], budget)
	clear(c[CPUEvent:][:24])
	res := &diffResult{event: -1}
	if translated {
		ref := NewInterpreter(m.ram, m.e)
		for i := 0; res.event < 0; i++ {
			steps, event := m.e.Run(testCPU, testRegs, i == 0)
			if event >= 0 {
				res.event = event
				break
			}
			if event := ref.Run(testCPU, testRegs, steps); event != 0 || binary.LittleEndian.Uint64(c[CPUBudget:]) == 0 {
				res.event = event
			}
		}
	} else {
		res.event = NewInterpreter(m.ram, nil).Run(testCPU, testRegs, budget)
	}
	copy(res.details[:], c[CPUEvent:])
	for i := range res.regs {
		res.regs[i] = binary.LittleEndian.Uint64(regs[8*i:])
	}
	res.sp = binary.LittleEndian.Uint64(regs[RegSP:])
	res.pc = binary.LittleEndian.Uint64(regs[RegPC:])
	res.nzcv = binary.LittleEndian.Uint32(regs[RegNZCV:])
	copy(res.vregs[:], regs[RegV:])
	res.budget = binary.LittleEndian.Uint64(c[CPUBudget:])
	for _, page := range m.pages {
		res.data = append(res.data, m.ram[m.phys(page):][:0x1000]...)
	}
	return res
}

func (p *diffProgram) listing() string {
	var s bytes.Buffer
	for i, w := range p.code {
		fmt.Fprintf(&s, "%#x: %08x\n", p.start+4*uint64(i), w)
	}
	return s.String()
}

// The registers of the random programs. x9 counts loops, x10 is a small
// index, x29 and x30 are the frame's and the link's, x25 to x27 are for
// calls and returns, and the bases are never data. x7, x11, x12, x14 and
// x16 are among the guest's registers that live in memory on an ARM64 host.
var (
	diffData  = []uint32{0, 4, 5, 6, 7, 8, 11, 13, 14, 15, 17, 18, 21, 22, 23, 24}
	diffBases = []uint32{31, 31, 31, 1, 2, 3, 12, 16, 19, 20}
)

const diffIndex = 10

// genDiffProgram makes a program: a body of random items and a system call,
// and after it the functions that the body calls.
func genDiffProgram(r *rand.Rand) *diffProgram {
	p := &diffProgram{nzcv: uint32(r.IntN(16)) << 28}
	for i := range p.regs {
		p.regs[i] = r.Uint64()
	}
	for _, b := range diffBases {
		if b != 31 {
			p.regs[b] = dataVA + uint64(r.IntN(0x2000))&^uint64(r.IntN(2)*7)
		}
	}
	p.regs[diffIndex] = uint64(r.IntN(64))
	p.sp = stackVA + uint64(r.IntN(64)-32)*16
	switch r.IntN(8) {
	case 0:
		// Not aligned as Linux has it: translated code that counts on
		// that may not take the access for one of a page.
		p.sp += uint64(1 + r.IntN(15))
	case 1:
		// In the page that only takes loads, between one that takes
		// stores too and one that is not there.
		p.sp = dataVA + 0x2000 + uint64(r.IntN(2))*0x1000 + uint64(r.IntN(64)-32)*16
	}
	for i := range p.vregs {
		p.vregs[i] = byte(r.Uint32())
	}
	p.data = make([]byte, 5*0x1000)
	for i := range p.data {
		p.data[i] = byte(r.Uint32())
	}
	g := &diffGen{r: r}
	nfuncs := r.IntN(4)
	g.body(20+r.IntN(40), nfuncs, 0)
	g.emit(svc)
	for f := range nfuncs {
		g.funcs = append(g.funcs, len(g.code))
		g.function(f, nfuncs)
	}
	for _, c := range g.calls {
		target := g.funcs[c.f]
		if c.blr {
			g.code[c.at] = 0x10000000 | uint32(target-c.at)&0x7ffff<<5 | 25 // adr x25, f
			continue
		}
		g.code[c.at] = 0x94000000 | uint32(target-c.at)&0x3ffffff
	}
	p.code = g.code
	// Start anywhere in the first page, often close to its end, so that
	// the program runs on into the second page.
	room := 0x2000/4 - len(p.code)
	off := r.IntN(min(room, 0x400))
	if r.IntN(2) == 0 {
		off = max(0, 0x400-r.IntN(len(p.code)+1))
	}
	p.start = codeVA + 4*uint64(off)
	return p
}

type diffGen struct {
	r     *rand.Rand
	code  []uint32
	calls []diffCall
	funcs []int
}

// diffCall is a call at code[at] of function f: BL, or ADR X25 and BLR X25.
type diffCall struct {
	at, f int
	blr   bool
}

func (g *diffGen) emit(w uint32) { g.code = append(g.code, w) }

func (g *diffGen) data() uint32 { return diffData[g.r.IntN(len(diffData))] }
func (g *diffGen) base() uint32 { return diffBases[g.r.IntN(len(diffBases))] }

// body emits n items. Functions from first on may be called, and a loop
// begun, outside a loop: x9 counts the rounds of one at a time.
func (g *diffGen) body(n, nfuncs, first int) { g.items(n, nfuncs, first, false) }

func (g *diffGen) items(n, nfuncs, first int, inLoop bool) {
	for i := 0; i < n; i++ {
		switch k := g.r.IntN(100); {
		case k < 62:
			g.access()
		case k < 72:
			g.alu()
		case k < 78:
			g.moveBase()
		case k < 84 && first < nfuncs && !inLoop:
			// A call, and an instruction that a function may return
			// past.
			c := diffCall{at: len(g.code), f: first + g.r.IntN(nfuncs-first), blr: g.r.IntN(3) == 0}
			g.calls = append(g.calls, c)
			g.emit(0x94000000)
			if c.blr {
				g.emit(0xd63f0320) // blr x25
			}
			g.emit(0xd2800000 | uint32(g.r.IntN(1<<16))<<5 | 26) // mov x26, #imm
		case k < 90:
			// A forward branch over the next items.
			skip := 1 + g.r.IntN(4)
			at := len(g.code)
			g.items(skip, nfuncs, first, inLoop)
			d := uint32(len(g.code) - at + 1)
			w := 0xb4000000 | d<<5 | g.data() // cbz
			if g.r.IntN(2) == 0 {
				w |= 1 << 24 // cbnz
			}
			g.code = append(g.code[:at], append([]uint32{w}, g.code[at:]...)...)
			// Calls in what moved: one place further on.
			for j := range g.calls {
				if g.calls[j].at >= at {
					g.calls[j].at++
				}
			}
		case k < 94 && n-i > 3 && !inLoop:
			// A loop of a few rounds.
			g.emit(0xd2800000 | uint32(2+g.r.IntN(4))<<5 | 9) // mov x9, #rounds
			top := len(g.code)
			g.items(1+g.r.IntN(5), nfuncs, first, true)
			g.emit(0xd1000400 | 9<<5 | 9) // sub x9, x9, #1
			g.emit(0xb5000000 | uint32(top-len(g.code))&0x7ffff<<5 | 9)
			i += 3
		default:
			g.emit(0xd503201f) // nop
		}
	}
}

// function f: a frame on the stack, its body, and the return: to the
// return address, past the instruction there, or through another register.
func (g *diffGen) function(f, nfuncs int) {
	g.emit(0xa9be7bfd) // stp x29, x30, [sp, #-32]!
	g.emit(0x910003fd) // mov x29, sp
	g.body(3+g.r.IntN(8), nfuncs, f+1)
	g.emit(0xa8c27bfd) // ldp x29, x30, [sp], #32
	switch g.r.IntN(6) {
	case 0:
		g.emit(0x910013de) // add x30, x30, #4
		g.emit(ret)
	case 1:
		g.emit(0xaa1e03fb) // mov x27, x30
		g.emit(0xd65f0360) // ret x27
	default:
		g.emit(ret)
	}
}

// alu emits arithmetic on data registers, some of which sets the flags.
func (g *diffGen) alu() {
	d, n, m := g.data(), g.data(), g.data()
	switch g.r.IntN(4) {
	case 0:
		g.emit(0x91000000 | uint32(g.r.IntN(4096))<<10 | n<<5 | d) // add
	case 1:
		g.emit(0xca000000 | m<<16 | n<<5 | d) // eor
	case 2:
		g.emit(0xf1000000 | uint32(g.r.IntN(4096))<<10 | n<<5 | d) // subs
	default:
		g.emit(0xab000000 | m<<16 | n<<5 | d) // adds
	}
}

// moveBase moves a base by a little, keeping the stack pointer aligned.
func (g *diffGen) moveBase() {
	b := g.base()
	imm := uint32(g.r.IntN(64))
	if b == 31 {
		imm &^= 15
	}
	op := uint32(0x91000000) // add
	if g.r.IntN(2) == 0 {
		op = 0xd1000000 // sub
	}
	g.emit(op | imm<<10 | b<<5 | b)
}

// access emits a load or a store.
func (g *diffGen) access() {
	b := g.base()
	rt := g.data()
	rt2 := g.data()
	for rt2 == rt {
		rt2 = g.data()
	}
	load := uint32(g.r.IntN(2))
	sp := b == 31
	switch g.r.IntN(9) {
	case 0, 1: // unsigned offset
		size := uint32(g.r.IntN(4))
		opc := load
		if load == 1 && size < 3 && g.r.IntN(4) == 0 {
			opc = 2 // signed into 64 bits
		}
		g.emit(size<<30 | 0x39000000 | opc<<22 | uint32(g.r.IntN(64))<<10 | b<<5 | rt)
	case 2: // unscaled
		size := uint32(g.r.IntN(4))
		g.emit(size<<30 | 0x38000000 | load<<22 | uint32(g.r.IntN(512)-256)&0x1ff<<12 | b<<5 | rt)
	case 3: // pre- or post-index
		size := uint32(g.r.IntN(4))
		imm := g.r.IntN(64) - 32
		if sp {
			imm &^= 15
		}
		form := uint32(0x400) // post
		if g.r.IntN(2) == 0 {
			form = 0xc00 // pre
		}
		g.emit(size<<30 | 0x38000000 | load<<22 | uint32(imm)&0x1ff<<12 | form | b<<5 | rt)
	case 4, 5: // pair of 64 bits
		imm := g.r.IntN(32) - 16
		form := []uint32{0xa9000000, 0xa9000000, 0xa9800000, 0xa8800000}[g.r.IntN(4)]
		if sp && form != 0xa9000000 {
			imm &^= 1
		}
		g.emit(form | load<<22 | uint32(imm)&0x7f<<15 | rt2<<10 | b<<5 | rt)
	case 6: // pair of 32 bits
		imm := g.r.IntN(32) - 16
		g.emit(0x29000000 | load<<22 | uint32(imm)&0x7f<<15 | rt2<<10 | b<<5 | rt)
	case 7: // vector registers: q, d, or a pair of q
		v := uint32(g.r.IntN(32))
		switch g.r.IntN(3) {
		case 0:
			g.emit(0x3d800000 | load<<22 | uint32(g.r.IntN(32))<<10 | b<<5 | v)
		case 1:
			g.emit(0xfd000000 | load<<22 | uint32(g.r.IntN(64))<<10 | b<<5 | v)
		default:
			v2 := (v + 1 + uint32(g.r.IntN(30))) % 32
			g.emit(0xad000000 | load<<22 | uint32(g.r.IntN(16)-8)&0x7f<<15 | v2<<10 | b<<5 | v)
		}
	default: // register offset, the index shifted by the size or not
		size := uint32(g.r.IntN(4))
		s := uint32(g.r.IntN(2))
		g.emit(size<<30 | 0x38206800 | load<<22 | diffIndex<<16 | s<<12 | b<<5 | rt)
	}
}
