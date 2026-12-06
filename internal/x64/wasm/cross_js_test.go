//go:build js

package wasm

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/adrianliechti/roomette/internal/mmu"
	"github.com/adrianliechti/roomette/internal/wasm/wasmtest"
	"github.com/adrianliechti/roomette/internal/x64"
)

// An xcrossCase is an instruction whose memory operand is n bytes at rbx,
// or at rsi + 4*rcx - 3 with index: one that loads, stores or both, of
// the general registers, SSE, AVX and AVX-512 (v4), whose opmasks select
// some elements or none. left says that the translator leaves it to the
// interpreter where it crosses into the next page.
type xcrossCase struct {
	name        string
	code        []byte
	n           int
	index, v4   bool
	write, left bool
	fp          bool  // of floating point, of numbers that raise nothing
	zeros       bool  // of memory of zeros
	rax, off    int64 // rax, and the operand's offset from rbx that it makes
}

var xcrossCases = []xcrossCase{
	{name: "mov ax, [rbx]", code: []byte{0x66, 0x8b, 0x03}, n: 2},
	{name: "mov eax, [rbx]", code: []byte{0x8b, 0x03}, n: 4},
	{name: "mov rax, [rbx]", code: []byte{0x48, 0x8b, 0x03}, n: 8},
	{name: "movzx eax, word [rbx]", code: []byte{0x0f, 0xb7, 0x03}, n: 2},
	{name: "movsx rax, word [rbx]", code: []byte{0x48, 0x0f, 0xbf, 0x03}, n: 2},
	{name: "movsxd rax, [rbx]", code: []byte{0x48, 0x63, 0x03}, n: 4},
	{name: "add rax, [rbx]", code: []byte{0x48, 0x03, 0x03}, n: 8},
	{name: "cmp [rbx], rax", code: []byte{0x48, 0x39, 0x03}, n: 8},
	{name: "test [rbx], eax", code: []byte{0x85, 0x03}, n: 4},
	{name: "imul rax, [rbx]", code: []byte{0x48, 0x0f, 0xaf, 0x03}, n: 8},
	{name: "cmovne rax, [rbx]", code: []byte{0x48, 0x0f, 0x45, 0x03}, n: 8},
	{name: "mov rax, [rsi+4*rcx-3]", code: []byte{0x48, 0x8b, 0x44, 0x8e, 0xfd}, n: 8, index: true},
	{name: "mov [rbx], ax", code: []byte{0x66, 0x89, 0x03}, n: 2, write: true},
	{name: "mov [rbx], eax", code: []byte{0x89, 0x03}, n: 4, write: true},
	{name: "mov [rbx], rax", code: []byte{0x48, 0x89, 0x03}, n: 8, write: true},
	{name: "mov qword [rbx], -5", code: []byte{0x48, 0xc7, 0x03, 0xfb, 0xff, 0xff, 0xff}, n: 8, write: true},
	{name: "mov dword [rsi+4*rcx-3], 0x12345678", code: []byte{0xc7, 0x44, 0x8e, 0xfd, 0x78, 0x56, 0x34, 0x12}, n: 4, index: true, write: true},
	{name: "add [rbx], rax", code: []byte{0x48, 0x01, 0x03}, n: 8, write: true},
	{name: "sub dword [rbx], 7", code: []byte{0x83, 0x2b, 0x07}, n: 4, write: true},
	{name: "inc word [rbx]", code: []byte{0x66, 0xff, 0x03}, n: 2, write: true},
	{name: "neg qword [rbx]", code: []byte{0x48, 0xf7, 0x1b}, n: 8, write: true},
	{name: "not dword [rbx]", code: []byte{0xf7, 0x13}, n: 4, write: true},
	{name: "shl qword [rbx], 3", code: []byte{0x48, 0xc1, 0x23, 0x03}, n: 8, write: true},
	{name: "xchg [rbx], rax", code: []byte{0x48, 0x87, 0x03}, n: 8, write: true},
	{name: "xadd [rbx], eax", code: []byte{0x0f, 0xc1, 0x03}, n: 4, write: true},
	{name: "lock add [rbx], rax", code: []byte{0xf0, 0x48, 0x01, 0x03}, n: 8, write: true},
	{name: "cmpxchg [rbx], rcx", code: []byte{0x48, 0x0f, 0xb1, 0x0b}, n: 8, write: true},
	{name: "adc [rbx], rax", code: []byte{0x48, 0x11, 0x03}, n: 8, write: true},
	{name: "rol word [rbx], cl", code: []byte{0x66, 0xd3, 0x03}, n: 2, write: true},
	{name: "movdqu xmm1, [rbx]", code: []byte{0xf3, 0x0f, 0x6f, 0x0b}, n: 16},
	{name: "movdqu [rbx], xmm1", code: []byte{0xf3, 0x0f, 0x7f, 0x0b}, n: 16, write: true},
	{name: "movups xmm2, [rbx]", code: []byte{0x0f, 0x10, 0x13}, n: 16},
	{name: "movupd [rbx], xmm2", code: []byte{0x66, 0x0f, 0x11, 0x13}, n: 16, write: true},
	{name: "lddqu xmm3, [rbx]", code: []byte{0xf2, 0x0f, 0xf0, 0x1b}, n: 16},
	{name: "movq xmm1, [rbx]", code: []byte{0xf3, 0x0f, 0x7e, 0x0b}, n: 8},
	{name: "movq [rbx], xmm1", code: []byte{0x66, 0x0f, 0xd6, 0x0b}, n: 8, write: true},
	{name: "movd xmm1, [rbx]", code: []byte{0x66, 0x0f, 0x6e, 0x0b}, n: 4},
	{name: "movd [rbx], xmm1", code: []byte{0x66, 0x0f, 0x7e, 0x0b}, n: 4, write: true},
	{name: "movsd xmm1, [rbx]", code: []byte{0xf2, 0x0f, 0x10, 0x0b}, n: 8},
	{name: "movsd [rbx], xmm1", code: []byte{0xf2, 0x0f, 0x11, 0x0b}, n: 8, write: true},
	{name: "movss xmm1, [rbx]", code: []byte{0xf3, 0x0f, 0x10, 0x0b}, n: 4},
	{name: "movss [rbx], xmm1", code: []byte{0xf3, 0x0f, 0x11, 0x0b}, n: 4, write: true},
	{name: "movhps xmm1, [rbx]", code: []byte{0x0f, 0x16, 0x0b}, n: 8},
	{name: "movlps [rbx], xmm1", code: []byte{0x0f, 0x13, 0x0b}, n: 8, write: true},
	{name: "addsd xmm1, [rbx]", code: []byte{0xf2, 0x0f, 0x58, 0x0b}, n: 8, fp: true},
	{name: "cvtsi2sd xmm1, qword [rbx]", code: []byte{0xf2, 0x48, 0x0f, 0x2a, 0x0b}, n: 8},
	{name: "pinsrw xmm1, [rbx], 3", code: []byte{0x66, 0x0f, 0xc4, 0x0b, 0x03}, n: 2},
	{name: "vmovdqu ymm1, [rbx]", code: []byte{0xc5, 0xfe, 0x6f, 0x0b}, n: 32},
	{name: "vmovdqu [rbx], ymm1", code: []byte{0xc5, 0xfe, 0x7f, 0x0b}, n: 32, write: true},
	{name: "vmovdqu xmm1, [rbx]", code: []byte{0xc5, 0xfa, 0x6f, 0x0b}, n: 16},
	{name: "vmovups [rbx], ymm2", code: []byte{0xc5, 0xfc, 0x11, 0x13}, n: 32, write: true},
	{name: "vpcmpeqb ymm1, ymm2, [rbx]", code: []byte{0xc5, 0xed, 0x74, 0x0b}, n: 32},
	{name: "vpaddd xmm1, xmm2, [rbx]", code: []byte{0xc5, 0xe9, 0xfe, 0x0b}, n: 16},
	{name: "vbroadcastss ymm1, [rbx]", code: []byte{0xc4, 0xe2, 0x7d, 0x18, 0x0b}, n: 4},
	{name: "vpminub ymm1, ymm2, [rbx]", code: []byte{0xc5, 0xed, 0xda, 0x0b}, n: 32},
	{name: "vmovq xmm1, [rbx]", code: []byte{0xc5, 0xfa, 0x7e, 0x0b}, n: 8},
	{name: "vmovq [rbx], xmm1", code: []byte{0xc5, 0xf9, 0xd6, 0x0b}, n: 8, write: true},
	{name: "vpmaskmovd ymm1, ymm2, [rbx]", code: []byte{0xc4, 0xe2, 0x6d, 0x8c, 0x0b}, n: 32, left: true},
	{name: "vpmaskmovd [rbx], ymm2, ymm1", code: []byte{0xc4, 0xe2, 0x6d, 0x8e, 0x0b}, n: 32, write: true, left: true},
	{name: "vfmadd231ps ymm1, ymm2, [rbx]", code: []byte{0xc4, 0xe2, 0x6d, 0xb8, 0x0b}, n: 32, fp: true},
	{name: "vmovdqu64 zmm1, [rbx]", code: []byte{0x62, 0xf1, 0xfe, 0x48, 0x6f, 0x0b}, n: 64, v4: true},
	{name: "vmovdqu64 [rbx], zmm1", code: []byte{0x62, 0xf1, 0xfe, 0x48, 0x7f, 0x0b}, n: 64, v4: true, write: true},
	{name: "vmovdqu64 ymm20, [rbx]", code: []byte{0x62, 0xe1, 0xfe, 0x28, 0x6f, 0x23}, n: 32, v4: true},
	{name: "vmovdqu8 zmm1{k1}, [rbx]", code: []byte{0x62, 0xf1, 0x7f, 0x49, 0x6f, 0x0b}, n: 64, v4: true},
	{name: "vmovdqu8 zmm1{k1}{z}, [rbx]", code: []byte{0x62, 0xf1, 0x7f, 0xc9, 0x6f, 0x0b}, n: 64, v4: true},
	{name: "vmovdqu32 [rbx]{k1}, zmm1", code: []byte{0x62, 0xf1, 0x7e, 0x49, 0x7f, 0x0b}, n: 64, v4: true, write: true},
	{name: "vmovdqu16 [rbx]{k2}, ymm3", code: []byte{0x62, 0xf1, 0xff, 0x2a, 0x7f, 0x1b}, n: 32, v4: true, write: true},
	{name: "vpaddd zmm1, zmm2, [rbx]", code: []byte{0x62, 0xf1, 0x6d, 0x48, 0xfe, 0x0b}, n: 64, v4: true},
	{name: "vpaddd zmm1{k1}, zmm2, [rbx]{1to16}", code: []byte{0x62, 0xf1, 0x6d, 0x59, 0xfe, 0x0b}, n: 4, v4: true},
	{name: "vpcmpeqb k1, zmm2, [rbx]", code: []byte{0x62, 0xf1, 0x6d, 0x48, 0x74, 0x0b}, n: 64, v4: true},
	{name: "vpcmpub k1{k2}, zmm2, [rbx], 4", code: []byte{0x62, 0xf3, 0x6d, 0x4a, 0x3e, 0x0b, 0x04}, n: 64, v4: true},
	{name: "vmovups [rbx], xmm17", code: []byte{0x62, 0xe1, 0x7c, 0x08, 0x11, 0x0b}, n: 16, v4: true, write: true},
	{name: "vaddps zmm1{k1}, zmm2, [rbx]", code: []byte{0x62, 0xf1, 0x6c, 0x49, 0x58, 0x0b}, n: 64, v4: true, fp: true},
	{name: "vmovsd xmm1{k1}, [rbx]", code: []byte{0x62, 0xf1, 0xff, 0x09, 0x10, 0x0b}, n: 8, v4: true},
	{name: "vmovsd [rbx]{k1}, xmm1", code: []byte{0x62, 0xf1, 0xff, 0x09, 0x11, 0x0b}, n: 8, v4: true, write: true},
	{name: "kmovq k1, [rbx]", code: []byte{0xc4, 0xe1, 0xf8, 0x90, 0x0b}, n: 8, v4: true},
	{name: "kmovd [rbx], k2", code: []byte{0xc4, 0xe1, 0xf9, 0x91, 0x13}, n: 4, v4: true, write: true},
	{name: "kmovw k3, [rbx]", code: []byte{0xc5, 0xf8, 0x90, 0x1b}, n: 2, v4: true},
	{name: "ldmxcsr [rbx]", code: []byte{0x0f, 0xae, 0x13}, n: 4, zeros: true},
	{name: "stmxcsr [rbx]", code: []byte{0x0f, 0xae, 0x1b}, n: 4, write: true},
	{name: "bt [rbx], rax", code: []byte{0x48, 0x0f, 0xa3, 0x03}, n: 8, rax: 5},
	{name: "bts [rbx], eax", code: []byte{0x0f, 0xab, 0x03}, n: 4, write: true, rax: 31},
	{name: "btr [rbx], ax", code: []byte{0x66, 0x0f, 0xb3, 0x03}, n: 2, write: true, rax: 0x10012, off: 2},
	{name: "bt [rbx], rax (-70)", code: []byte{0x48, 0x0f, 0xa3, 0x03}, n: 8, rax: -70, off: -16},
	{name: "bts qword [rbx], 5", code: []byte{0x48, 0x0f, 0xba, 0x2b, 0x05}, n: 8, write: true},
	{name: "cmpxchg8b [rbx]", code: []byte{0x0f, 0xc7, 0x0b}, n: 8, write: true},
	{name: "lock cmpxchg8b [rbx]", code: []byte{0xf0, 0x0f, 0xc7, 0x0b}, n: 8, write: true},
}

// xcrossPages are the pages that an access crosses from and into: both
// that may be written, one that is not mapped, and one that may be read.
var xcrossPages = []struct {
	name        string
	first, next uint64 // flags of the pages, 0 for none
}{
	{"rw rw", mmu.R | mmu.W | mmu.D, mmu.R | mmu.W | mmu.D},
	{"rw none", mmu.R | mmu.W | mmu.D, 0},
	{"rw ro", mmu.R | mmu.W | mmu.D, mmu.R},
	{"ro rw", mmu.R, mmu.R | mmu.W | mmu.D},
	{"none rw", 0, mmu.R | mmu.W | mmu.D},
}

// TestWasmCrossPageX86 runs instructions whose memory crosses into the
// next page, and those whose memory ends at the end of a page or starts
// at the start of the next, against the interpreter: at every offset
// across the start of the next page, in pages that may be written, read
// or not accessed, where one that faults writes nothing, and the x87
// registers, where translated code has its copy of the bytes, are as they
// were. Twice each, so that the second finds the pages in the table.
// Translated code makes the access, or finds its fault, but of one that
// crosses where the translator leaves it (left), or of one whose fault
// is the interpreter's to find.
func TestWasmCrossPageX86(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	const at = xtData + 0x10000 // the start of the second page
	saved := x64.SupportedISA
	defer func() { x64.SupportedISA = saved }()
	var leftOver []string
	for _, cc := range xcrossCases {
		x64.SupportedISA = saved
		if cc.v4 {
			x64.SupportedISA |= x64.V4ISA
		}
		for _, pg := range xcrossPages {
			crossed := false
			for j := range cc.n + 1 {
				m := newXMachine()
				for k, flags := range []uint64{pg.first, pg.next} {
					if flags != 0 {
						p := m.MapPage(at-0x1000+uint64(k)*0x1000, flags)
						r.Read(m.RAM[p:][:4096])
					}
				}
				code := append(append([]byte{}, cc.code...), cc.code...)
				ram := xRandomImageOn(r, m, code)
				va := uint64(at - j)
				le.PutUint64(ram[xtRegs+8*3:], va-uint64(cc.off)) // rbx
				if cc.index {
					le.PutUint64(ram[xtRegs+8*1:], 5)       // rcx
					le.PutUint64(ram[xtRegs+8*6:], va-20+3) // rsi
				}
				if cc.rax != 0 {
					le.PutUint64(ram[xtRegs:], uint64(cc.rax))
				}
				r.Read(ram[xtRegs+xrScratch:][:128]) // the x87 registers
				le.PutUint32(ram[xtRegs+xrMXCSR:], 0x1f80)
				if cc.v4 {
					le.PutUint64(ram[xtRegs+xrXCR0:], 0xe7)
					for k := range 32 {
						r.Read(ram[xtRegs+ymmOff(k):][:64])
					}
					for k := range 8 {
						v := r.Uint64()
						switch r.Intn(4) {
						case 0:
							v = 0
						case 1:
							v = ^uint64(0)
						}
						le.PutUint64(ram[xtRegs+x64.FrameK+8*k:], v)
					}
				}
				if cc.fp || cc.zeros {
					// Of 0x3f bytes, 0.75 or 4.8e-4, wherever they start.
					for _, p := range []uint64{at - 0x1000, at} {
						pt := mmu.Tables{RAM: ram, PGD: wasmtest.PGD}
						if pp, ok := pt.Walk(p, mmu.V); ok {
							fill(ram[pp<<12:][:4096], map[bool]byte{true: 0x3f, false: 0}[cc.fp])
						}
					}
				}
				if cc.fp {
					for k := range 16 {
						if cc.v4 {
							fill(ram[xtRegs+ymmOff(k):][:64], 0x3f)
						} else {
							fill(ram[xtRegs+ymmOff(k):][:32], 0x3f)
						}
					}
				}
				name := fmt.Sprintf("%s (% x), %s, %d bytes before the page", cc.name, cc.code, pg.name, j)
				g := xcompare(t, name, ram, xtBudget)
				if t.Failed() {
					return
				}
				// Translated code makes the access, or finds the fault of
				// one whose faults are not the interpreter's.
				if j == 0 || j == cc.n {
					continue
				}
				crossed = true
				interp := g.JIT.Stats.Interpreted
				faults := pg.first == 0 || pg.next == 0 || cc.write && pg != xcrossPages[0]
				if interp != 0 && !cc.left && !faults {
					t.Errorf("%s: the interpreter ran %d times", name, interp)
				}
				if interp != 0 && !faults && cc.left {
					leftOver = append(leftOver, name)
				}
			}
			if !crossed {
				t.Errorf("%s: never crossed", cc.name)
			}
		}
	}
	t.Logf("left to the interpreter: %d", len(leftOver))
}

func fill(b []byte, v byte) {
	for i := range b {
		b[i] = v
	}
}

// TestWasmCrossPageRIP loads from addresses relative to the instruction
// that cross into the next page of code: of an instruction in the block's
// first page, and of one in its second.
func TestWasmCrossPageRIP(t *testing.T) {
	r := rand.New(rand.NewSource(6))
	for _, l := range []struct {
		name string
		code []byte // with a disp32 at its end
		n    int
	}{
		{"mov rax, [rip+d]", []byte{0x48, 0x8b, 0x05}, 8},
		{"movdqu xmm1, [rip+d]", []byte{0xf3, 0x0f, 0x6f, 0x0d}, 16},
		{"vmovdqu ymm1, [rip+d]", []byte{0xc5, 0xfe, 0x6f, 0x0d}, 32},
	} {
		for j := range 2 * (l.n + 1) {
			// The instruction at the start of the first page of code, or
			// of the second, after a NOP at the end of the first, in a
			// block that goes on into a page that is not the one after
			// the first in the kernel's memory; the address j bytes
			// before the second page.
			at, pre, m := uint64(xtCode), []byte{}, newXMachine()
			if j > l.n {
				at, pre, m = xtCode+0x1000-2, []byte{0x66, 0x90}, newXMachineApart(mmu.R|mmu.X)
				j -= l.n + 1
			}
			for k := range 2 * 4096 {
				m.RAM[m.Phys(xtCode+uint64(k))] = byte(r.Intn(256))
			}
			ram := xRandomImageOn(r, m, nil)
			next := at + uint64(len(pre)+len(l.code)+4)
			code := le.AppendUint32(append(pre, l.code...), uint32(xtCode+0x1000-uint64(j)-next))
			m.codeAt(at, append(code, 0x0f, 0x05)) // SYSCALL
			le.PutUint64(ram[xtRegs+xrRIP:], at)
			name := fmt.Sprintf("%s at %#x, %d bytes before the page", l.name, at, j)
			g := xcompare(t, name, ram, xtBudget)
			if t.Failed() {
				return
			}
			if g.JIT.Stats.Interpreted != 0 {
				t.Errorf("%s: the interpreter ran %d times", name, g.JIT.Stats.Interpreted)
			}
		}
	}
}
