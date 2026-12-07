//go:build js

package wasm

import (
	"fmt"
	"math"
	"math/rand"
	"os"
	"strconv"
	"testing"

	"github.com/adrianliechti/roomette/internal/mmu"
	"github.com/adrianliechti/roomette/internal/x64"
	x "golang.org/x/arch/x86/x86asm"
)

// The EVEX instructions of the random programs, at x86-64-v4: every form
// that the decoder takes, of registers and of memory, with opmasks,
// zeroing and broadcasts; the VEX instructions of the opmask registers;
// and memory that the opmask selects only some elements of, at the end of
// the pages that may be written, before one that may only be read or one
// that is not there.

// withV4 has the guest be x86-64-v4 for the test.
func withV4(t *testing.T) {
	saved := x64.SupportedISA
	x64.SupportedISA |= x64.V4ISA
	t.Cleanup(func() { x64.SupportedISA = saved })
}

// An evexEnc is a form that the decoder takes: its map, prefix, opcode and
// W, and the ModRM.reg that it needs, or -1 if it takes any; whether it
// is EVEX, or VEX of the opmask registers.
type evexEnc struct {
	m, pp, op, w byte
	digit        int
	evex         bool
}

// evexBytes encodes an instruction of form e: vector length l, registers
// reg, vvvv and rm (or memory, the ModRM and what follows in mem, with
// the X and B of its registers), the opmask aaa, EVEX.z and EVEX.b, and a
// constant after it.
func evexBytes(e evexEnc, l, reg, vvvv, rm, aaa int, z, b bool, mem []byte, xb, bb int, imm byte) []byte {
	if e.digit >= 0 {
		reg = reg&^7 | e.digit
	}
	modrm := []byte{0xc0 | byte(reg&7)<<3 | byte(rm&7)}
	xx, bx := rm>>4&1, rm>>3&1
	if mem != nil {
		modrm = append([]byte{mem[0] | byte(reg&7)<<3}, mem[1:]...)
		xx, bx = xb, bb
	}
	if !e.evex {
		out := []byte{0xc4, byte(^reg>>3&1)<<7 | byte(^xx&1)<<6 | byte(^bx&1)<<5 | e.m,
			e.w<<7 | byte(^vvvv&15)<<3 | byte(l&1)<<2 | e.pp, e.op}
		return append(append(out, modrm...), imm)
	}
	p0 := byte(^reg>>3&1)<<7 | byte(^xx&1)<<6 | byte(^bx&1)<<5 | byte(^reg>>4&1)<<4 | e.m
	p1 := e.w<<7 | byte(^vvvv&15)<<3 | 4 | e.pp
	p2 := byte(l&3)<<5 | byte(^vvvv>>4&1)<<3 | byte(aaa&7)
	if z {
		p2 |= 0x80
	}
	if b {
		p2 |= 0x10
	}
	out := []byte{0x62, p0, p1, p2, e.op}
	return append(append(out, modrm...), imm)
}

// evexDecode decodes b, an instruction that may have a constant byte
// more than it takes: it gives the instruction's bytes.
func evexDecode(b []byte) (x.Inst, []byte, bool) {
	i, err := x64.Decode(b)
	if err != nil || i.Op == 0 || i.Len < len(b)-1 || i.Len > len(b) {
		return i, nil, false
	}
	return i, b[:i.Len], true
}

// evexEncs are the forms that the decoder takes.
var evexEncs = func() []evexEnc {
	var encs []evexEnc
	mem := []byte{0x43, 0x01}
	for _, evex := range []bool{true, false} {
		maps := []byte{1, 2, 3}
		if !evex {
			maps = []byte{1, 3}
		}
		for _, m := range maps {
			for pp := range byte(4) {
				for op := range 256 {
					for w := range byte(2) {
						e := evexEnc{m: m, pp: pp, op: byte(op), w: w, evex: evex}
						var ops [8]x.Op
						for digit := range 8 {
							e.digit = digit
							for l := range 3 {
								for _, mm := range [][]byte{nil, mem} {
									i, _, ok := evexDecode(evexBytes(e, l, 1, 0, 2, 0, false, false, mm, 0, 0, 0))
									if ok && x64.IsEVEX(&i) == evex && (evex || x64.IsOpmask(&i)) {
										ops[digit] = i.Op
									}
								}
							}
						}
						same := true
						for _, o := range ops {
							same = same && o == ops[0]
						}
						if same && ops[0] != 0 {
							e.digit = -1
							encs = append(encs, e)
							continue
						}
						for digit, o := range ops {
							if o != 0 {
								e.digit = digit
								encs = append(encs, e)
							}
						}
					}
				}
			}
		}
	}
	return encs
}()

// evexKMasks are the opmask registers' patterns.
func evexKMask(r *rand.Rand) uint64 {
	switch r.Intn(8) {
	case 0:
		return 0
	case 1:
		return ^uint64(0)
	case 2:
		return 1<<r.Intn(64) - 1
	case 3:
		return []uint64{0x5555555555555555, 0xaaaaaaaaaaaaaaaa, 0xff, 0xffff, 0xf0f0, 0x3, 0x1}[r.Intn(7)]
	}
	return r.Uint64()
}

// evexInst emits a random instruction of AVX-512, of memory if mem; at
// the end of the pages that may be written if edge, which rsi points
// near.
func (a *xasm) evexInst(mem, edge bool) {
	r := a.r
	for {
		e := evexEncs[r.Intn(len(evexEncs))]
		for range 20 {
			l := r.Intn(3)
			// Mostly ZMM0 to ZMM7, which have numbers of floating point.
			v := func() int {
				if r.Intn(3) == 0 {
					return r.Intn(32)
				}
				return r.Intn(8)
			}
			reg, vvvv, rm := v(), v(), v()
			if !e.evex {
				reg, vvvv, rm = r.Intn(8), r.Intn(8), r.Intn(8)
				if r.Intn(4) == 0 {
					reg, rm = r.Intn(16), r.Intn(16) // general registers
				}
			}
			if r.Intn(3) == 0 {
				vvvv = 0
			}
			aaa := 0
			if r.Intn(3) != 0 {
				aaa = r.Intn(8)
			}
			z, b := r.Intn(3) == 0, r.Intn(4) == 0
			if !mem && r.Intn(4) != 0 {
				b = false // a rounding, mostly not
			}
			var mm []byte
			xb, bb := 0, 0
			switch {
			case !mem:
			case edge:
				mm = []byte{0x46, byte(r.Intn(3) - 1)} // [rsi + disp8*N]
			case r.Intn(3) == 0:
				mm, xb = []byte{0x44, byte(r.Intn(4))<<6 | 4<<3 | 3, byte(r.Intn(8) - 4)}, 1 // [rbx + r12*s + disp8*N]
			default:
				mm = []byte{0x43, byte(r.Intn(8) - 4)} // [rbx + disp8*N]
			}
			i, b2, ok := evexDecode(evexBytes(e, l, reg, vvvv, rm, aaa, z, b, mm, xb, bb, byte(r.Intn(256))))
			if !ok || x64.IsEVEX(&i) != e.evex || !e.evex && !x64.IsOpmask(&i) {
				continue
			}
			// Not the registers that address memory.
			if rg, isReg := i.Args[0].(x.Reg); isReg {
				if n, _, _ := x64.RegInfo(rg); n == 3 || n == 4 || n == 6 || n == 12 {
					continue
				}
			}
			a.b = append(a.b, b2...)
			if !e.evex && r.Intn(3) == 0 {
				a.b = append(a.b, 0x0f, 0x90|byte(r.Intn(16)), 0xc0) // SETcc AL, of KORTEST's or KTEST's flags
			}
			return
		}
	}
}

// evexImage is a random image whose 32 ZMM registers have random bits
// and numbers of floating point, and whose opmask registers have
// patterns. With edge, rsi points near the end of the pages that may be
// written, after which a page may only be read, or is not there.
func evexImage(r *rand.Rand, code []byte, edge bool) []byte {
	m := newXMachine()
	ro := edge && r.Intn(2) == 0
	if ro {
		m.MapPage(xtData+0x2000, mmu.R)
	}
	ram := xRandomImageOn(r, m, code)
	if ro {
		r.Read(ram[m.Phys(xtData+0x2000):][:4096])
	}
	le.PutUint64(ram[xtRegs+xrXCR0:], 0xe7)
	for k := range 32 {
		z := ram[xtRegs+ymmOff(k):][:64]
		if k >= 16 {
			r.Read(z[:32])
		}
		r.Read(z[32:])
		if k >= 8 && k < 16 || r.Intn(3) == 0 {
			continue
		}
		single := r.Intn(2) == 0
		for e := range 16 {
			f := xtFloats[r.Intn(len(xtFloats))]
			if r.Intn(2) == 0 {
				f = (2*r.Float64() - 1) * math.Ldexp(1, r.Intn(60)-30)
			}
			switch {
			case single:
				le.PutUint32(z[4*e:], math.Float32bits(float32(f)))
			case e%2 == 0:
				le.PutUint64(z[4*e:], math.Float64bits(f))
			}
		}
	}
	for k := range 8 {
		le.PutUint64(ram[xtRegs+x64.FrameK+8*k:], evexKMask(r))
	}
	if edge {
		le.PutUint64(ram[xtRegs+8*6:], xtData+0x2000-64+uint64(4*r.Intn(16)))
	}
	return ram
}

// TestWasmRandomEVEX runs programs of AVX-512.
func TestWasmRandomEVEX(t *testing.T) {
	withV4(t)
	seed := int64(11)
	if v, err := strconv.ParseInt(os.Getenv("WT_SEED"), 10, 64); err == nil {
		seed = v
	}
	r := rand.New(rand.NewSource(seed))
	total, interpreted := xtTotal, xtInterpreted
	for n := range 3000 {
		a := &xasm{r: r, avoid: 6}
		edge := r.Intn(4) == 0
		for range 20 {
			switch k := r.Intn(10); {
			case k < 5:
				a.evexInst(false, false)
			case k < 9:
				a.evexInst(true, edge && r.Intn(2) == 0)
			default:
				a.vexInst(r.Intn(2) == 0)
			}
		}
		xcompare(t, fmt.Sprintf("program %d % x", n, a.b), evexImage(r, a.b, edge), 1<<20)
		if t.Failed() {
			return
		}
	}
	t.Logf("%d instructions, %d of them translated", xtTotal-total, xtTotal-total-(xtInterpreted-interpreted))
}

// TestWasmRandomVEXv4 runs the programs of AVX, AVX2 and FMA on a guest of
// x86-64-v4, whose instructions of VEX clear the upper halves of the ZMM
// registers.
func TestWasmRandomVEXv4(t *testing.T) {
	withV4(t)
	r := rand.New(rand.NewSource(13))
	for n := range 1000 {
		a := &xasm{r: r}
		for range 20 {
			a.vexInst(r.Intn(3) == 0)
		}
		xcompare(t, fmt.Sprintf("program %d % x", n, a.b), evexImage(r, a.b, false), 1<<20)
		if t.Failed() {
			return
		}
	}
}

// TestWasmRandomVEXLoopsv4 runs loops of instructions of VEX, which clear
// the upper halves of the ZMM registers, and of EVEX that the translator
// takes, which write them, whose blocks clear each half once, or once
// round the loop: now and then a branch back to the start in the middle,
// and the count in memory, so that the instructions may write any general
// register.
func TestWasmRandomVEXLoopsv4(t *testing.T) {
	withV4(t)
	r := rand.New(rand.NewSource(17))
	cpu := x64.New(nil, nil)
	page := make([]byte, 4096)
	for n := range 1000 {
		a := &xasm{r: r}
		a.b = append(a.b, 0xc7, 0x83, 0x00, 0xf9, 0xff, 0xff) // mov dword [rbx-0x700], k
		a.b = le.AppendUint32(a.b, uint32(1+r.Intn(8)))
		start := len(a.b)
		again := func() {
			a.b = append(a.b, 0x83, 0xab, 0x00, 0xf9, 0xff, 0xff, 0x01, 0x0f, 0x8f) // sub dword [rbx-0x700], 1; jg start
			a.b = le.AppendUint32(a.b, uint32(start-len(a.b)-4))
		}
		body := 2 + r.Intn(12)
		for k := range body {
			switch q := r.Intn(12); {
			case k < body-1 && q == 0:
				again()
			case q < 3:
				for {
					from := len(a.b)
					a.evexInst(r.Intn(2) == 0, false)
					clear(page)
					copy(page, a.b[from:])
					if _, took, _ := translate(cpu, page, 0, nil, xtFeatures); took > 0 {
						break
					}
					a.b = a.b[:from]
				}
			default:
				a.vexInst(r.Intn(3) == 0)
			}
		}
		again()
		slice := uint64(1 << 20)
		if n%3 == 0 {
			slice = uint64(1 + r.Intn(40))
		}
		xcompare(t, fmt.Sprintf("loop %d % x", n, a.b), evexImage(r, a.b, false), slice)
		if t.Failed() {
			return
		}
	}
}
