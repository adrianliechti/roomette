//go:build amd64 || arm64

package x64

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

// A spanCase is an instruction whose memory operand is n bytes at rbx, at
// rsi+4*rcx-3 with index, or relative to the instruction's own address
// with rip (disp32 at the end of code). span says that the engine makes
// the access itself where it reaches into the next page and both pages
// allow it (span); the others are the interpreter's then.
type spanCase struct {
	name             string
	code             []byte
	n                int
	write, span      bool
	index, rip, zero bool // zero: of memory of zeros
}

var spanCases = []spanCase{
	{name: "mov ax, [rbx]", code: []byte{0x66, 0x8b, 0x03}, n: 2, span: true},
	{name: "mov eax, [rbx]", code: []byte{0x8b, 0x03}, n: 4, span: true},
	{name: "mov rax, [rbx]", code: []byte{0x48, 0x8b, 0x03}, n: 8, span: true},
	{name: "mov r9, [rbx]", code: []byte{0x4c, 0x8b, 0x0b}, n: 8, span: true},
	{name: "movzx eax, word [rbx]", code: []byte{0x0f, 0xb7, 0x03}, n: 2, span: true},
	{name: "movsx rax, word [rbx]", code: []byte{0x48, 0x0f, 0xbf, 0x03}, n: 2, span: true},
	{name: "movsx cx, word [rbx]", code: []byte{0x66, 0x0f, 0xbf, 0x0b}, n: 2, span: true},
	{name: "movsxd rax, [rbx]", code: []byte{0x48, 0x63, 0x03}, n: 4, span: true},
	{name: "mov rax, [rsi+4*rcx-3]", code: []byte{0x48, 0x8b, 0x44, 0x8e, 0xfd}, n: 8, index: true, span: true},
	{name: "mov rax, [rip+d]", code: []byte{0x48, 0x8b, 0x05}, n: 8, rip: true, span: true},
	{name: "mov [rbx], ax", code: []byte{0x66, 0x89, 0x03}, n: 2, write: true, span: true},
	{name: "mov [rbx], eax", code: []byte{0x89, 0x03}, n: 4, write: true, span: true},
	{name: "mov [rbx], r10", code: []byte{0x4c, 0x89, 0x13}, n: 8, write: true, span: true},
	{name: "movnti [rbx], rax", code: []byte{0x48, 0x0f, 0xc3, 0x03}, n: 8, write: true, span: true},
	{name: "mov qword [rbx], -5", code: []byte{0x48, 0xc7, 0x03, 0xfb, 0xff, 0xff, 0xff}, n: 8, write: true, span: true},
	{name: "mov word [rbx], 0x1234", code: []byte{0x66, 0xc7, 0x03, 0x34, 0x12}, n: 2, write: true, span: true},
	{name: "mov dword [rsi+4*rcx-3], 0x12345678", code: []byte{0xc7, 0x44, 0x8e, 0xfd, 0x78, 0x56, 0x34, 0x12}, n: 4, index: true, write: true, span: true},
	{name: "add rax, [rbx]", code: []byte{0x48, 0x03, 0x03}, n: 8},
	{name: "add [rbx], rax", code: []byte{0x48, 0x01, 0x03}, n: 8, write: true},
	{name: "xchg [rbx], rax", code: []byte{0x48, 0x87, 0x03}, n: 8, write: true},
	{name: "movdqu xmm1, [rbx]", code: []byte{0xf3, 0x0f, 0x6f, 0x0b}, n: 16, span: true},
	{name: "movdqu [rbx], xmm1", code: []byte{0xf3, 0x0f, 0x7f, 0x0b}, n: 16, write: true, span: true},
	{name: "movups xmm10, [rbx]", code: []byte{0x44, 0x0f, 0x10, 0x13}, n: 16, span: true},
	{name: "movupd [rbx], xmm2", code: []byte{0x66, 0x0f, 0x11, 0x13}, n: 16, write: true, span: true},
	{name: "lddqu xmm3, [rbx]", code: []byte{0xf2, 0x0f, 0xf0, 0x1b}, n: 16, span: true},
	{name: "movdqu xmm1, [rip+d]", code: []byte{0xf3, 0x0f, 0x6f, 0x0d}, n: 16, rip: true, span: true},
	{name: "movq xmm1, [rbx]", code: []byte{0xf3, 0x0f, 0x7e, 0x0b}, n: 8, span: true},
	{name: "movq [rbx], xmm1", code: []byte{0x66, 0x0f, 0xd6, 0x0b}, n: 8, write: true, span: true},
	{name: "movd xmm1, [rbx]", code: []byte{0x66, 0x0f, 0x6e, 0x0b}, n: 4, span: true},
	{name: "movd [rbx], xmm1", code: []byte{0x66, 0x0f, 0x7e, 0x0b}, n: 4, write: true, span: true},
	{name: "movsd xmm1, [rbx]", code: []byte{0xf2, 0x0f, 0x10, 0x0b}, n: 8, span: true},
	{name: "movsd [rbx], xmm1", code: []byte{0xf2, 0x0f, 0x11, 0x0b}, n: 8, write: true, span: true},
	{name: "movss xmm1, [rbx]", code: []byte{0xf3, 0x0f, 0x10, 0x0b}, n: 4, span: true},
	{name: "movss [rbx], xmm1", code: []byte{0xf3, 0x0f, 0x11, 0x0b}, n: 4, write: true, span: true},
	{name: "movhps xmm1, [rbx]", code: []byte{0x0f, 0x16, 0x0b}, n: 8},
	{name: "paddd xmm1, [rbx]", code: []byte{0x66, 0x0f, 0xfe, 0x0b}, n: 16},
	{name: "vmovdqu ymm1, [rbx]", code: []byte{0xc5, 0xfe, 0x6f, 0x0b}, n: 32, span: true},
	{name: "vmovdqu [rbx], ymm1", code: []byte{0xc5, 0xfe, 0x7f, 0x0b}, n: 32, write: true, span: true},
	{name: "vmovdqu xmm1, [rbx]", code: []byte{0xc5, 0xfa, 0x6f, 0x0b}, n: 16, span: true},
	{name: "vmovups [rbx], ymm2", code: []byte{0xc5, 0xfc, 0x11, 0x13}, n: 32, write: true, span: true},
	{name: "vlddqu ymm3, [rbx]", code: []byte{0xc5, 0xff, 0xf0, 0x1b}, n: 32, span: true},
	{name: "vmovq xmm1, [rbx]", code: []byte{0xc5, 0xfa, 0x7e, 0x0b}, n: 8, span: true},
	{name: "vmovq [rbx], xmm1", code: []byte{0xc5, 0xf9, 0xd6, 0x0b}, n: 8, write: true, span: true},
	{name: "vmovd xmm1, [rbx]", code: []byte{0xc5, 0xf9, 0x6e, 0x0b}, n: 4, span: true},
	{name: "vmovsd xmm1, [rbx]", code: []byte{0xc5, 0xfb, 0x10, 0x0b}, n: 8, span: true},
	{name: "vmovss [rbx], xmm1", code: []byte{0xc5, 0xfa, 0x11, 0x0b}, n: 4, write: true, span: true},
	{name: "vpcmpeqb ymm1, ymm2, [rbx]", code: []byte{0xc5, 0xed, 0x74, 0x0b}, n: 32},
	{name: "vmovdqu64 zmm1, [rbx]", code: []byte{0x62, 0xf1, 0xfe, 0x48, 0x6f, 0x0b}, n: 64, span: true},
	{name: "vmovdqu64 [rbx], zmm1", code: []byte{0x62, 0xf1, 0xfe, 0x48, 0x7f, 0x0b}, n: 64, write: true, span: true},
	{name: "vmovdqu64 ymm20, [rbx]", code: []byte{0x62, 0xe1, 0xfe, 0x28, 0x6f, 0x23}, n: 32, span: true},
	{name: "vmovups [rbx], xmm17", code: []byte{0x62, 0xe1, 0x7c, 0x08, 0x11, 0x0b}, n: 16, write: true, span: true},
	{name: "vmovsd xmm1{k1}, [rbx]", code: []byte{0x62, 0xf1, 0xff, 0x09, 0x10, 0x0b}, n: 8},
	{name: "vmovdqu8 zmm1{k1}, [rbx]", code: []byte{0x62, 0xf1, 0x7f, 0x49, 0x6f, 0x0b}, n: 64},
	{name: "vmovdqu8 zmm1{k1}{z}, [rbx]", code: []byte{0x62, 0xf1, 0x7f, 0xc9, 0x6f, 0x0b}, n: 64},
	{name: "vmovdqu32 [rbx]{k1}, zmm1", code: []byte{0x62, 0xf1, 0x7e, 0x49, 0x7f, 0x0b}, n: 64, write: true},
	{name: "vpaddd zmm1, zmm2, [rbx]", code: []byte{0x62, 0xf1, 0x6d, 0x48, 0xfe, 0x0b}, n: 64},
	{name: "kmovq k1, [rbx]", code: []byte{0xc4, 0xe1, 0xf8, 0x90, 0x0b}, n: 8},
	{name: "ldmxcsr [rbx]", code: []byte{0x0f, 0xae, 0x13}, n: 4, zero: true},
}

// spanPages are the access of the page that an access starts in and of
// the next one (testMemory.access): both may be written, the next is not
// mapped or may only be read, or the first may only be read or is not
// mapped.
var spanPages = []struct {
	name        string
	first, next uint8
}{
	{"rw rw", 3, 3},
	{"rw none", 3, 0},
	{"rw ro", 3, 1},
	{"ro rw", 1, 3},
	{"none rw", 0, 3},
}

// TestEngineSpans runs instructions whose memory reaches from page 2 into
// page 3, and those whose memory ends at the end of page 2 or starts at
// the start of page 3, on the engine and on the interpreter, at every
// offset across the start of page 3: the registers, the memory, the event
// and where a fault is have to be the same, and nothing is written where a
// page faults. Twice on the engine, so that the second time the table has
// the pages, as the first left them.
//
// Where the engine has to make an access into two pages itself (span), it
// does, unless the instruction never reached it: a VEX instruction is the
// interpreter's on a host without AVX-512 (lowZMM) while the upper half of
// its ZMM register is not zeros, as it is at every other offset here.
func TestEngineSpans(t *testing.T) {
	withV4(t)
	for ci, sc := range spanCases {
		made := 0
		for pi, pages := range spanPages {
			var cpus [2]*CPU
			var frames [2]*registers
			var bases [2]registers
			for native := range cpus {
				c, m, r := bareCPU()
				c.SetISA(^uint64(0))
				r.xcr0 = taskXCR0()
				if native == 1 {
					c.EnableNative()
					if c.eng == nil || !c.eng.ready() {
						c.Close()
						cpus[0].Close()
						t.Skip("executable memory unavailable")
					}
				}
				m.access[2], m.access[3] = pages.first, pages.next
				cpus[native], frames[native], bases[native] = c, r, *r
			}
			for j := 0; j <= sc.n; j++ {
				va := 3*4096 - uint64(j)
				// The state at the start: the same for each run.
				rng := rand.New(rand.NewPCG(uint64(ci), uint64(pi<<8|j)))
				var start registers
				for i := range start.gpr {
					start.gpr[i] = rng.Uint64()
				}
				for i := range start.zmm {
					for k := range start.zmm[i] {
						if k < 32 || j%2 == 0 {
							start.zmm[i][k] = byte(rng.Uint32())
						}
					}
				}
				for i := range start.k {
					start.k[i] = rng.Uint64()
				}
				var data [2][4096]byte
				if !sc.zero {
					for i := range data {
						for k := range data[i] {
							data[i][k] = byte(rng.Uint32())
						}
					}
				}
				code := append([]byte(nil), sc.code...)
				switch {
				case sc.index:
					start.gpr[1] = 5 // rcx
					start.gpr[6] = va + 3 - 4*5
				case sc.rip:
					end := uint64(len(code) + 4)
					code = le.AppendUint32(code, uint32(va-end))
				default:
					start.gpr[3] = va // rbx
				}
				code = append(code, 0xf4) // hlt

				type result struct {
					regs   registers
					pages  [2][4096]byte
					ending [40]byte // left, the count, the event, the access and the address of a fault
				}
				var want result
				for k := range 3 {
					native := min(k, 1)
					c := cpus[native]
					m := c.mem.(*testMemory)
					r := frames[native]
					clear(m.page[0][:])
					copy(m.page[0][:], code)
					if native == 1 {
						c.Flush(0, 4096)
					}
					m.page[2], m.page[3] = data[0], data[1]
					regs := bases[native]
					regs.gpr, regs.zmm, regs.k = start.gpr, start.zmm, start.k
					*r = regs
					le.PutUint64(c.ram[32:], 0)
					var spans, left uint64
					if native == 1 {
						spans, left = c.eng.stats.Spans, c.eng.stats.Why[3]
					}
					run(c, 100)
					got := result{regs: *r, pages: [2][4096]byte{m.page[2], m.page[3]}}
					copy(got.ending[:], c.ram[24:64])
					if native == 0 {
						want = got
						continue
					}
					where := "the engine"
					if k == 2 {
						where = "the engine, again"
					}
					if got.ending != want.ending {
						t.Errorf("%s, %s pages, %d bytes in the first: %s ends with % x, the interpreter with % x", sc.name, pages.name, j, where, got.ending, want.ending)
					}
					if !ExactFlags && le.Uint32(want.ending[16:]) == fault {
						// The flags may be dead there.
						got.regs.flags |= ArithmeticFlags
						want.regs.flags |= ArithmeticFlags
					}
					if got.regs != want.regs {
						t.Errorf("%s, %s pages, %d bytes in the first: %s leaves other registers than the interpreter (rip %#x, %#x)", sc.name, pages.name, j, where, got.regs.rip, want.regs.rip)
					}
					for p := range got.pages {
						if !bytes.Equal(got.pages[p][:], want.pages[p][:]) {
							t.Errorf("%s, %s pages, %d bytes in the first: %s leaves page %d other than the interpreter", sc.name, pages.name, j, where, 2+p)
						}
					}
					// The engine made the access itself where it should.
					allowed := pages.first&pages.next&1 != 0
					if sc.write {
						allowed = pages.first&pages.next&2 != 0
					}
					n := c.eng.stats.Spans - spans
					made += int(n)
					switch {
					case !sc.span || !allowed || j == 0 || j == sc.n:
						if n != 0 {
							t.Errorf("%s, %s pages, %d bytes in the first: %s made %d accesses into two pages itself, want none", sc.name, pages.name, j, where, n)
						}
					case n != 1 && c.eng.stats.Why[3] != left:
						t.Errorf("%s, %s pages, %d bytes in the first: %s made %d accesses into two pages itself, and left %d to the interpreter, want 1 and none",
							sc.name, pages.name, j, where, n, c.eng.stats.Why[3]-left)
					}
				}
			}
			for _, c := range cpus {
				c.Close()
			}
		}
		if sc.span && made == 0 {
			t.Errorf("%s: the engine made no access into two pages itself", sc.name)
		}
	}
}
