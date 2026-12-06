//go:build js

package wasm

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/mmu"
)

// A crossCase is a load or store whose base is x1, or SP with sp, of n
// bytes at the base plus disp, with its first register 5 and its second
// 6, and x4 a register offset of 9. wback says that it adds to the base.
// left says that the translator leaves it to the interpreter where it
// crosses into the next page: one through SP aligned, which does not, or
// one of a general register at a scaled offset other than 0, a field.
type crossCase struct {
	name                   string
	word                   uint32
	n                      int
	disp                   int64
	store, wback, sp, left bool
	el                     int // of a pair, the size of an element
}

// crossCases are the loads and stores of single registers of X, W and H,
// and of Q, D, S and H, in all their addressing modes, the sign-extending
// ones too; of pairs; of structures, of several registers and of one
// element; and some through SP.
func crossCases() []crossCase {
	var cs []crossCase
	add := func(c crossCase) { cs = append(cs, c) }
	for _, s := range []struct {
		name         string
		size, v, opc uint32
		n            int
	}{
		{"strh", 1, 0, 0, 2}, {"ldrh", 1, 0, 1, 2}, {"ldrsh x", 1, 0, 2, 2}, {"ldrsh w", 1, 0, 3, 2},
		{"str w", 2, 0, 0, 4}, {"ldr w", 2, 0, 1, 4}, {"ldrsw", 2, 0, 2, 4},
		{"str x", 3, 0, 0, 8}, {"ldr x", 3, 0, 1, 8},
		{"str h", 1, 1, 0, 2}, {"ldr h", 1, 1, 1, 2}, {"str s", 2, 1, 0, 4}, {"ldr s", 2, 1, 1, 4},
		{"str d", 3, 1, 0, 8}, {"ldr d", 3, 1, 1, 8}, {"str q", 0, 1, 2, 16}, {"ldr q", 0, 1, 3, 16},
	} {
		word := s.size<<30 | s.v<<26 | s.opc<<22 | 1<<5 | 5
		store := s.opc == 0 || s.v == 1 && s.opc == 2
		imm9 := func(v int64) uint32 { return uint32(v) & 0x1ff << 12 }
		for _, m := range []struct {
			mode  string
			word  uint32
			disp  int64
			wback bool
		}{
			{"[x1]", 0x39000000, 0, false},
			{"[x1, #n]", 0x39000000 | 1<<10, int64(s.n), false},
			{"[x1, #-3] (ldur)", 0x38000000 | imm9(-3), -3, false},
			{"[x1], #5", 0x38000400 | imm9(5), 0, true},
			{"[x1, #-7]!", 0x38000c00 | imm9(-7), -7, true},
			{"[x1, x4]", 0x38200800 | 4<<16 | 3<<13, 9, false},
		} {
			add(crossCase{name: s.name + " " + m.mode, word: m.word | word, n: s.n, disp: m.disp, store: store, wback: m.wback,
				left: s.v == 0 && m.mode == "[x1, #n]"})
		}
	}
	for _, p := range []struct {
		name      string
		opc, v, l uint32
		el        int
	}{
		{"stp w", 0, 0, 0, 4}, {"ldp w", 0, 0, 1, 4}, {"ldpsw", 1, 0, 1, 4}, {"stp x", 2, 0, 0, 8}, {"ldp x", 2, 0, 1, 8},
		{"stp s", 0, 1, 0, 4}, {"ldp s", 0, 1, 1, 4}, {"stp d", 1, 1, 0, 8}, {"ldp d", 1, 1, 1, 8},
		{"stp q", 2, 1, 0, 16}, {"ldp q", 2, 1, 1, 16},
	} {
		word := 0x28000000 | p.opc<<30 | p.v<<26 | p.l<<22 | 6<<10 | 1<<5 | 5
		imm7 := func(v int) uint32 { return uint32(v) & 0x7f << 15 }
		for _, m := range []struct {
			mode string
			word uint32
			disp int64
		}{
			{"[x1, #el]", 2<<23 | imm7(1), int64(p.el)},
			{"[x1], #2*el", 1<<23 | imm7(2), 0},
			{"[x1, #-el]!", 3<<23 | imm7(-1), -int64(p.el)},
			{"[x1, #-2*el] (np)", imm7(-2), -2 * int64(p.el)},
		} {
			if p.name == "ldpsw" && m.word>>23 == 0 {
				continue // no LDNP of words, sign-extended
			}
			add(crossCase{name: p.name + " " + m.mode, word: m.word | word, n: 2 * p.el, disp: m.disp, store: p.l == 0,
				wback: m.word>>23&1 != 0, el: p.el})
		}
	}
	for _, s := range []struct {
		name               string
		q, l, opcode, size uint32
		n                  int
	}{
		{"1 .8b", 0, 1, 7, 0, 8}, {"1 .16b", 1, 1, 7, 0, 16}, {"1 x2 .4s", 1, 1, 10, 2, 32},
		{"1 x3 .2d", 1, 1, 6, 3, 48}, {"1 x4 .8h", 1, 1, 2, 1, 64}, {"2 .4h", 0, 1, 8, 1, 16},
		{"2 .8h", 1, 1, 8, 1, 32}, {"3 .16b", 1, 1, 4, 0, 48}, {"4 .4s", 1, 1, 0, 2, 64},
	} {
		for _, l := range []uint32{1, 0} {
			name := map[uint32]string{1: "ld", 0: "st"}[l] + s.name
			word := 0x0c000000 | s.q<<30 | l<<22 | s.opcode<<12 | s.size<<10 | 1<<5 | 5
			add(crossCase{name: name, word: word, n: s.n, store: l == 0})
			add(crossCase{name: name + " post", word: word | 1<<23 | 31<<16, n: s.n, store: l == 0, wback: true})
		}
	}
	for _, s := range []struct {
		name                     string
		q, l, r, opcode, s, size uint32
		n                        int
	}{
		{"ld1 {.h}[5]", 1, 1, 0, 2, 0, 2, 2}, {"st1 {.h}[3]", 0, 0, 0, 2, 1, 2, 2},
		{"ld1 {.s}[3]", 1, 1, 0, 4, 1, 0, 4}, {"st1 {.s}[1]", 0, 0, 0, 4, 1, 0, 4},
		{"ld1 {.d}[1]", 1, 1, 0, 4, 0, 1, 8}, {"st1 {.d}[0]", 0, 0, 0, 4, 0, 1, 8},
		{"ld2 {.d}[1]", 1, 1, 1, 4, 0, 1, 16}, {"st2 {.s}[2]", 1, 0, 1, 4, 0, 0, 8},
		{"ld3 {.s}[2]", 1, 1, 0, 5, 0, 0, 12}, {"st3 {.h}[7]", 1, 0, 0, 3, 1, 2, 6},
		{"ld4 {.d}[1]", 1, 1, 1, 5, 0, 1, 32}, {"st4 {.d}[0]", 0, 0, 1, 5, 0, 1, 32},
		{"ld1r {.4s}", 1, 1, 0, 6, 0, 2, 4}, {"ld2r {.2d}", 1, 1, 1, 6, 0, 3, 16},
		{"ld4r {.2d}", 1, 1, 1, 7, 0, 3, 32},
	} {
		word := 0x0d000000 | s.q<<30 | s.l<<22 | s.r<<21 | s.opcode<<13 | s.s<<12 | s.size<<10 | 1<<5 | 5
		add(crossCase{name: s.name, word: word, n: s.n, store: s.l == 0})
		add(crossCase{name: s.name + " post x4", word: word | 1<<23 | 4<<16, n: s.n, store: s.l == 0, wback: true})
	}
	add(crossCase{name: "ldr x [sp, #8]", word: 0xf94007e5, n: 8, disp: 8, sp: true, left: true})
	add(crossCase{name: "ldur x [sp, #-3]", word: 0xf85fd3e5, n: 8, disp: -3, sp: true})
	add(crossCase{name: "str q [sp, #16]", word: 0x3d8007e5, n: 16, disp: 16, store: true, sp: true, left: true})
	add(crossCase{name: "stp x [sp, #-16]!", word: 0xa9bf1be5, n: 16, disp: -16, store: true, wback: true, sp: true, left: true})
	add(crossCase{name: "ldp q [sp, #32]", word: 0xad411be5, n: 32, disp: 32, sp: true, el: 16})
	return cs
}

// crossPages are the pages that an access crosses from and into: both
// that may be written, one that is not mapped, and one that may be read.
var crossPages = []struct {
	name        string
	first, next uint64 // flags of the pages, 0 for none
}{
	{"rw rw", mmu.R | mmu.W | mmu.D, mmu.R | mmu.W | mmu.D},
	{"rw none", mmu.R | mmu.W | mmu.D, 0},
	{"rw ro", mmu.R | mmu.W | mmu.D, mmu.R},
	{"ro rw", mmu.R, mmu.R | mmu.W | mmu.D},
	{"none rw", 0, mmu.R | mmu.W | mmu.D},
}

// TestWasmCrossPage runs loads and stores that cross into the next page,
// and those that end at the end of a page or start at the start of the
// next, against the interpreter: in pages that may be written, read or
// not accessed, where a store that faults stores nothing. Twice each, so
// that the second finds the pages in the table. Translated code makes the
// access, or finds its fault, but of one that crosses where the translator
// leaves it (left).
func TestWasmCrossPage(t *testing.T) {
	r := rand.New(rand.NewSource(9))
	const at = 0x900000 // the start of the second page
	for _, cc := range crossCases() {
		for pi, pg := range crossPages {
			// Where the access starts: so many bytes before the second
			// page.
			js := []int{0, 1, cc.n - 1, cc.n}
			if pi == 0 {
				js = js[:0]
				for j := range cc.n + 1 {
					if cc.n <= 16 || j < 4 || j > cc.n-4 || j%8 == 0 || r.Intn(4) == 0 {
						js = append(js, j)
					}
				}
			} else if cc.el != 0 {
				js = append(js, cc.el-1, cc.el, cc.el+1)
			}
			for _, j := range js {
				m := newWMachine(mmu.R | mmu.X)
				for k, flags := range []uint64{pg.first, pg.next} {
					if flags != 0 {
						p := m.MapPage(at-0x1000+uint64(k)*0x1000, flags)
						r.Read(m.RAM[p:][:4096])
					}
				}
				m.code(wtCode, []uint32{cc.word, cc.word, 0xd4000001})
				for g := range 31 {
					m.setReg(g, wtValue(r))
				}
				m.setReg(4, 9)
				m.setReg(31, wtStack+0x800)
				if cc.sp {
					m.setReg(31, uint64(at-j)-uint64(cc.disp))
				} else {
					m.setReg(1, uint64(at-j)-uint64(cc.disp))
				}
				for i := range 512 {
					m.RAM[wtRegs+a64.RegV+i] = byte(r.Intn(256))
				}
				le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
				name := fmt.Sprintf("%s (%08x), %s, %d bytes before the page", cc.name, cc.word, pg.name, j)
				g := compare(t, name, m.RAM, wtBudget)
				if t.Failed() {
					return
				}
				// Translated code makes the access or finds the fault.
				if !(cc.left && j > 0 && j < cc.n) && g.JIT.Stats.Interpreted != 0 {
					t.Errorf("%s: the interpreter ran %d times", name, g.JIT.Stats.Interpreted)
				}
			}
		}
	}
}

// TestWasmCrossPageLiteral loads literals that cross into the next page of
// code.
func TestWasmCrossPageLiteral(t *testing.T) {
	for _, l := range []struct {
		name   string
		word   uint32
		n      int
		within int
	}{
		{"ldr x", 0x58000005, 8, 4},
		{"ldr d", 0x5c000005, 8, 4},
		{"ldr q", 0x9c000005, 16, 4},
		{"ldr q", 0x9c000005, 16, 8},
		{"ldr q", 0x9c000005, 16, 12},
		{"ldrsw", 0x98000005, 4, 4},
	} {
		m := newWMachine(mmu.R | mmu.X)
		imm := uint32(0x1000-l.within) / 4
		m.code(wtCode, []uint32{l.word | imm<<5, 0xd4000001})
		for k := range 64 {
			m.code(wtCode+0xf00+4*uint64(k), []uint32{0x01020304 * uint32(k+1)})
			m.code(wtCode+0x1000+4*uint64(k), []uint32{0x0a0b0c0d * uint32(k+1)})
		}
		le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
		m.setReg(31, wtStack+0x800)
		name := fmt.Sprintf("%s, %d bytes before the page", l.name, l.within)
		g := compare(t, name, m.RAM, wtBudget)
		if l.within < l.n && g.JIT.Stats.Interpreted != 0 {
			t.Errorf("%s: the interpreter ran %d times", name, g.JIT.Stats.Interpreted)
		}
	}
}
