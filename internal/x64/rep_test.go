//go:build amd64 || arm64

package x64

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"
)

// The repeated STOS and MOVS of each size, each followed by HLT.
var repOps = [][]byte{
	{0xf3, 0xaa}, {0x66, 0xf3, 0xab}, {0xf3, 0xab}, {0xf3, 0x48, 0xab}, // STOS
	{0xf3, 0xa4}, {0x66, 0xf3, 0xa5}, {0xf3, 0xa5}, {0xf3, 0x48, 0xa5}, // MOVS
}

func TestSharedSTOSWidths(t *testing.T) {
	const value = 0x8877665544332211
	var word [8]byte
	le.PutUint64(word[:], value)
	for _, n := range []int{1, 2, 4, 8} {
		for off := range 64 {
			for count := range 70 {
				got := bytes.Repeat([]byte{0xcc}, off+count*n+16)
				want := bytes.Clone(got)
				copy(want[off:], bytes.Repeat(word[:n], count))
				sharedSTOS(got[off:off+count*n], value, n)
				if !bytes.Equal(got, want) {
					t.Fatalf("width %d, offset %d, count %d: incorrect fill or changed guard bytes", n, off, count)
				}
			}
		}
	}
}

// repPair is an interpreter and a processor that translates, with the
// instructions of repOps at 0x10 apart, and pages 2 to 4 to write to.
type repPair struct {
	c [2]*CPU
	m [2]*testMemory
	r [2]*registers
}

func newRepPair(t *testing.T, code []byte) *repPair {
	var p repPair
	for i := range 2 {
		p.c[i], p.m[i], p.r[i] = testCPU(t)
		p.m[i].access[3] = 3
		for j, op := range repOps {
			copy(p.m[i].page[0][0x10*j:], append(op, 0xf4))
		}
		copy(p.m[i].page[1][:], code)
	}
	p.c[1].EnableNative()
	if p.c[1].eng == nil || !p.c[1].eng.ready() {
		t.Skip("executable memory unavailable")
	}
	return &p
}

// run runs both from the same registers and memory, and fails t if they
// end differently.
func (p *repPair) run(t *testing.T, seed uint64, rip, rcx, rdi, rsi, rbx, budget uint64, what string) {
	t.Helper()
	var events [2]uint64
	for i := range 2 {
		rng := rand.New(rand.NewPCG(seed, 1))
		for pg := 2; pg < 5; pg++ {
			for j := range p.m[i].page[pg] {
				p.m[i].page[pg][j] = byte(rng.Uint32())
			}
		}
		r := p.r[i]
		r.rip, r.gpr[0], r.gpr[1], r.gpr[7], r.gpr[6], r.gpr[3] = rip, 0x8877665544332211, rcx, rdi, rsi, rbx
		events[i] = run(p.c[i], budget)
	}
	ri, rn := p.r[0], p.r[1]
	if events[0] != events[1] || ri.rip != rn.rip || ri.gpr != rn.gpr {
		t.Fatalf("%s: event %d, rip %#x, registers %#x; the interpreter's are %d, %#x, %#x",
			what, events[1], rn.rip, rn.gpr, events[0], ri.rip, ri.gpr)
	}
	if *ri != *rn {
		t.Fatalf("%s: the registers differ from the interpreter's", what)
	}
	if p.m[0].page != p.m[1].page {
		t.Fatalf("%s: the memory differs from the interpreter's", what)
	}
	if string(p.c[0].ram[24:64]) != string(p.c[1].ram[24:64]) {
		t.Fatalf("%s: budget, count and event %x, the interpreter's are %x", what, p.c[1].ram[24:64], p.c[0].ram[24:64])
	}
}

// A repeated STOS or MOVS runs a page at a time, translated as interpreted:
// across pages, with elements that span two, over what it has just
// written, and into a page that is not there or is not to be written, with
// the same registers, memory and count of instructions.
func TestEngineRepAcrossPages(t *testing.T) {
	p := newRepPair(t, nil)
	rng := rand.New(rand.NewPCG(1, 2))
	place := func() uint64 {
		switch rng.IntN(4) {
		case 0:
			return 0x2000 + rng.Uint64N(0x3000) // anywhere
		case 1:
			return 0x3000 - rng.Uint64N(16) // at the end of a page
		case 2:
			return 0x5000 - rng.Uint64N(256) // near the page that is not there
		}
		return 0x2000 + rng.Uint64N(4)<<12 // at the start of a page
	}
	for i := range 3000 {
		op := rng.IntN(len(repOps))
		size := uint64(1) << (op % 4)
		rdi, rsi := place(), place()
		if rng.IntN(4) == 0 {
			rsi = rdi - rng.Uint64N(24) // copies what it has just written
		}
		var rcx uint64
		switch rng.IntN(4) {
		case 0:
			rcx = rng.Uint64N(4)
		case 1:
			rcx = rng.Uint64N(0x3000) / size
		default:
			rcx = rng.Uint64N(0x2000) / size
		}
		p.run(t, uint64(i), 0x10*uint64(op), rcx, rdi, rsi, 0, 1000,
			fmt.Sprintf("% x with rcx %#x, rdi %#x, rsi %#x", repOps[op], rcx, rdi, rsi))
	}
	if p.c[1].NativeInstructions == 0 {
		t.Fatal("nothing ran translated")
	}
}

// The budget can end in the middle of a repeated STOS or MOVS, which then
// stops at a page as the interpreter does.
func TestEngineRepBudget(t *testing.T) {
	p := newRepPair(t, []byte{
		0xb9, 0xff, 0x2f, 0, 0, // mov ecx,0x2fff
		0xbf, 0x01, 0x20, 0, 0, // mov edi,0x2001
		0xbe, 0x00, 0x20, 0, 0, // mov esi,0x2000
		0xf3, 0xa4, // rep movsb, over three pages
		0xff, 0xcb, // dec ebx
		0x75, 0xeb, // jnz to the start
		0xf4,
	})
	for budget := uint64(64); budget < 160; budget++ {
		p.run(t, budget, 0x1000, 0, 0, 0, 40, budget, fmt.Sprintf("budget %d", budget))
	}
	if p.c[1].NativeInstructions == 0 {
		t.Fatal("nothing ran translated")
	}
}
