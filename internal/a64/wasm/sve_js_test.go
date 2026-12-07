//go:build js

package wasm

import (
	"bytes"
	"fmt"
	"math"
	"math/rand"
	"os"
	"strconv"
	"testing"

	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/mmu"
	"github.com/adrianliechti/roomette/internal/wasm/wasmtest"
)

// sveWord is a random instruction of SVE that the interpreter takes: mostly
// of an encoding that the translator takes, now and then of another. The
// base of a load or a store is in the middle of a page, at the end of one
// (x2, before one that is mapped, x5 before one that is not) or in one
// that is not mapped (x3), and its index small.
func sveWord(r *rand.Rand) uint32 {
	for {
		g := r.Intn(16)
		if len(zForms[g]) == 0 {
			continue
		}
		f := zForms[g][r.Intn(len(zForms[g]))]
		if f.run == nil && r.Intn(8) != 0 {
			continue
		}
		word := uint32(g>>1)<<29 | 1<<26 | uint32(g&1)<<24 | r.Uint32()&0xffffff
		word = word&^f.mask | f.value
		if g >= 8 {
			word = word&^(31<<5) | []uint32{1, 1, 2, 3, 5, 31}[r.Intn(6)]<<5
			if word>>13&3 == 2 || word>>13&7 == 0 || word>>13&7 == 6 || r.Intn(2) == 0 {
				word = word&^(31<<16) | []uint32{4, 7, 31}[r.Intn(3)]<<16
			}
		}
		if legal(word) {
			return word
		}
	}
}

// svePredicate is a random value of a predicate: all elements, none, the
// first few, or any of bytes, halfwords, words or doublewords.
func svePredicate(r *rand.Rand) uint16 {
	switch r.Intn(8) {
	case 0, 1:
		return 0xffff
	case 2:
		return 0
	case 3:
		return uint16(1<<r.Intn(17) - 1)
	case 4:
		return uint16(r.Uint32()) & 0x5555
	case 5:
		return uint16(r.Uint32()) & 0x1111
	case 6:
		return uint16(r.Uint32()) & 0x0101
	}
	return uint16(r.Uint32())
}

// randomSVEImage is randomImage with random predicates and FFR, x5 near
// the end of the last page of data, and x7 a small index. In half of them
// all of Z0 to Z31 have numbers, mostly ordinary ones, and FPSR mostly has
// Inexact, as after any arithmetic: the translator works out all the
// elements at once then.
func randomSVEImage(r *rand.Rand, words []uint32) []byte {
	ram := randomImage(r, words)
	le.PutUint64(ram[wtRegs+regOff(5):], wtData+0x2000-16+4*uint64(r.Intn(5)))
	le.PutUint64(ram[wtRegs+regOff(7):], uint64(r.Intn(40)))
	for p := range 16 {
		le.PutUint16(ram[wtRegs+a64.RegP+2*p:], svePredicate(r))
	}
	le.PutUint16(ram[wtRegs+a64.RegFFR:], svePredicate(r))
	if r.Intn(2) == 0 {
		for v := range 32 {
			single := r.Intn(2) == 0
			for e := range 4 {
				x := math.Ldexp(2*r.Float64()-1, r.Intn(40)-20)
				if r.Intn(4) == 0 {
					x = wtFloats[r.Intn(len(wtFloats))]
				}
				at := wtRegs + a64.RegV + 16*v + 4*e
				switch {
				case single:
					le.PutUint32(ram[at:], math.Float32bits(float32(x)))
				case e%2 == 0:
					le.PutUint64(ram[at:], math.Float64bits(x))
				}
			}
		}
		if r.Intn(4) != 0 {
			le.PutUint32(ram[wtRegs+a64.RegFPSR:], le.Uint32(ram[wtRegs+a64.RegFPSR:])|1<<4)
		}
	}
	return ram
}

// TestWasmRandomSVE runs programs of random instructions of SVE, with
// conditional branches on the flags that they set, against the interpreter:
// with random predicates, FFR, FPCR and FPSR, and loads and stores that
// fault, at the ends of pages too.
func TestWasmRandomSVE(t *testing.T) {
	seed := int64(7)
	if v, err := strconv.ParseInt(os.Getenv("WT_SEED"), 10, 64); err == nil {
		seed = v
	}
	r := rand.New(rand.NewSource(seed))
	total, interpreted := wtTotal, wtInterpreted
	programs := 3000
	if v, err := strconv.Atoi(os.Getenv("WT_PROGRAMS")); err == nil {
		programs = v
	}
	for n := range programs {
		var words []uint32
		for len(words) < 30 {
			switch r.Intn(10) {
			case 0:
				words = append(words, 0x54000040|uint32(r.Intn(14))) // b.cond .+8
			default:
				words = append(words, sveWord(r))
			}
		}
		image := randomSVEImage(r, words)
		compare(t, fmt.Sprintf("program %d %08x", n, words), bytes.Clone(image), wtBudget)
		if t.Failed() {
			// The first instruction that the two do not agree after.
			for k := 1; k <= len(words); k++ {
				m := &wmachine{&wasmtest.Machine{RAM: bytes.Clone(image)}}
				for j := k; j < len(words); j++ {
					m.code(wtCode+4*uint64(j), []uint32{0xd503201f})
				}
				ref := bytes.Clone(m.RAM)
				want := runRef(ref, wtBudget)
				g := newJSGuest(t, m.RAM)
				got := g.Run(wtBudget, a64.RegPC, a64.EvBudget)
				if d := diffState(g.Memory(), ref); d != "" || fmt.Sprint(got) != fmt.Sprint(want) {
					t.Logf("after %08x (%d): %v %v %s", words[k-1], k, got, want, d)
					break
				}
			}
			return
		}
	}
	t.Logf("%d instructions, %d of them translated", wtTotal-total, wtTotal-total-(wtInterpreted-interpreted))
}

// wtSVELoops are loops of SVE as compilers make them, each ended by an SVC:
// x0 is the number of elements, x1 to x3 point at the data.
var wtSVELoops = map[string][]uint32{
	// The sum of the products of two arrays of singles, in order.
	"dot": {
		0x2f00e400, // movi d0, #0
		0xd2800004, // mov x4, #0
		0x25a00fe0, // whilelo p0.s, wzr, w0
		0xa5444021, // 1: ld1w {z1.s}, p0/z, [x1, x4, lsl #2]
		0xa5444042, // ld1w {z2.s}, p0/z, [x2, x4, lsl #2]
		0x65828041, // fmul z1.s, p0/m, z1.s, z2.s
		0x65982020, // fadda s0, p0, s0, z1.s
		0x04b0e3e4, // incw x4
		0x25a00c80, // whilelo p0.s, w4, w0
		0x54ffff44, // b.mi 1b
		0xd4000001, // svc #0
	},
	// y = a*x + y, of singles.
	"saxpy": {
		0xd2800004, // mov x4, #0
		0x25a00fe0, // whilelo p0.s, wzr, w0
		0x8540c062, // ld1rw {z2.s}, p0/z, [x3]
		0xa5444020, // 1: ld1w {z0.s}, p0/z, [x1, x4, lsl #2]
		0xa5444041, // ld1w {z1.s}, p0/z, [x2, x4, lsl #2]
		0x65a00041, // fmla z1.s, p0/m, z2.s, z0.s
		0xe5444041, // st1w {z1.s}, p0, [x2, x4, lsl #2]
		0x04b0e3e4, // incw x4
		0x25a00c80, // whilelo p0.s, w4, w0
		0x54ffff44, // b.mi 1b
		0xd4000001, // svc #0
	},
	// memcpy of x0 bytes, at most 32, as the C library's.
	"copy": {
		0x0420e3e6, // cntb x6
		0x25201fe0, // whilelo p0.b, xzr, x0
		0x25201cc1, // whilelo p1.b, x6, x0
		0xa400a040, // ld1b {z0.b}, p0/z, [x2]
		0xa401a441, // ld1b {z1.b}, p1/z, [x2, #1, mul vl]
		0xe400e020, // st1b {z0.b}, p0, [x1]
		0xe401e421, // st1b {z1.b}, p1, [x1, #1, mul vl]
		0xd4000001, // svc #0
	},
	// strlen with first-fault loads, which may fault past the last page.
	"strlen": {
		0x2518e3e2, // ptrue p2.b
		0xd2800004, // mov x4, #0
		0x252c9000, // 1: setffr
		0xa4046820, // ldff1b {z0.b}, p2/z, [x1, x4]
		0x2558f040, // rdffrs p0.b, p2/z
		0x540000a2, // b.nlast 2f
		0x25008801, // cmpeq p1.b, p2/z, z0.b, #0
		0x54000101, // b.any 3f
		0x0430e3e4, // incb x4
		0x17fffff9, // b 1b
		0x25008001, // 2: cmpeq p1.b, p0/z, z0.b, #0
		0x54000081, // b.any 3f
		0x25208005, // cntp x5, p0, p0.b
		0x8b050084, // add x4, x4, x5
		0x17fffff4, // b 1b
		0x25904821, // 3: brkb p1.b, p2/z, p1.b
		0x25208825, // cntp x5, p2, p1.b
		0x8b050080, // add x0, x4, x5
		0xd4000001, // svc #0
	},
	// The sum of the positive differences of two arrays of words, in
	// doublewords.
	"isum": {
		0xd2800004, // mov x4, #0
		0x25f8c000, // mov z0.d, #0
		0x25a00fe0, // whilelo p0.s, wzr, w0
		0xa5444021, // 1: ld1w {z1.s}, p0/z, [x1, x4, lsl #2]
		0xa5444042, // ld1w {z2.s}, p0/z, [x2, x4, lsl #2]
		0x24828031, // cmpgt p1.s, p0/z, z1.s, z2.s
		0x0420bc23, // movprfx z3, z1
		0x04810443, // sub z3.s, p1/m, z3.s, z2.s
		0x05f03864, // sunpklo z4.d, z3.s
		0x05f13865, // sunpkhi z5.d, z3.s
		0x04e40000, // add z0.d, z0.d, z4.d
		0x04e50000, // add z0.d, z0.d, z5.d
		0x04b0e3e4, // incw x4
		0x25a00c80, // whilelo p0.s, w4, w0
		0x54fffea4, // b.mi 1b
		0x25d8e3e3, // ptrue p3.d
		0x04c12c00, // uaddv d0, p3, z0.d
		0x9e660000, // fmov x0, d0
		0xd4000001, // svc #0
	},
}

// TestWasmSVELoops runs loops of SVE as compilers make them, of all lengths
// up to a few vectors, at the ends of pages too.
func TestWasmSVELoops(t *testing.T) {
	r := rand.New(rand.NewSource(8))
	for _, name := range []string{"dot", "saxpy", "copy", "strlen", "isum"} {
		for n := range 40 {
			m := newWMachine(mmu.R | mmu.X)
			m.code(wtCode, wtSVELoops[name])
			count := uint64(n % 33)
			m.setReg(0, count)
			m.setReg(1, wtData+0x100+uint64(r.Intn(16))*4)
			m.setReg(2, wtData+0x1000-uint64(r.Intn(64))*4)
			m.setReg(3, wtData+0x1800)
			if n%4 == 3 {
				// The second array ends at the end of the last page.
				m.setReg(2, wtData+0x2000-4*count)
			}
			m.setReg(31, wtStack+0x800)
			le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
			for k := range 0x2000 / 4 {
				f := float32(r.Intn(1<<12)-1<<11) / 64
				le.PutUint32(m.RAM[m.Phys(wtData+uint64(4*k)):], math.Float32bits(f))
			}
			if name == "strlen" {
				// A string up to the end of the data, or past it.
				m.setReg(1, wtData+0x2000-uint64(r.Intn(100)))
				for k := range 0x2000 {
					m.RAM[m.Phys(wtData+uint64(k))] = byte(1 + r.Intn(255))
				}
				if n%3 != 0 {
					m.RAM[m.Phys(wtData+0x1fff)-uint64(r.Intn(40))] = 0
				}
			}
			if n%2 == 0 {
				le.PutUint32(m.RAM[wtRegs+a64.RegFPSR:], 1<<4) // IXC
			}
			compare(t, fmt.Sprintf("%s %d", name, n), m.RAM, wtBudget)
			compare(t, fmt.Sprintf("%s %d in slices", name, n), m.RAM, uint64(1+r.Intn(20)))
			if t.Failed() {
				return
			}
		}
	}
}

// The random instructions of SVE have loads and stores among them.
func TestSVEWordHasLoadsAndStores(t *testing.T) {
	r, mem := rand.New(rand.NewSource(7)), 0
	for range 200000 {
		if sveWord(r)>>31 != 0 {
			mem++
		}
	}
	if mem == 0 {
		t.Fatal("sveWord makes no loads or stores")
	}
}

// A first-fault or non-fault load that crosses into a page that is there
// loads what the interpreter loads: the elements of the first page, with
// FFR for the rest. x2 is 8 bytes before the end of a page.
func TestWasmFirstFaultAcrossPages(t *testing.T) {
	for _, words := range [][]uint32{{0xa41f6040}, {0xa410a040}} { // ldff1b z0.b, p0/z, [x2, xzr]; ldnf1b z0.b, p0/z, [x2]
		image := randomImage(rand.New(rand.NewSource(1)), words)
		le.PutUint16(image[wtRegs+a64.RegP:], 0xffff)
		le.PutUint16(image[wtRegs+a64.RegFFR:], 0xffff)
		compare(t, fmt.Sprintf("%08x", words), image, wtBudget)
	}
}
