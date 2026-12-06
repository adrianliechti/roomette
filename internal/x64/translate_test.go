//go:build amd64 || arm64

package x64

import (
	"encoding/hex"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"
)

// Each snippet runs on the interpreter and on the translator, from the same
// registers and memory: everything that a program can see afterwards has to
// be the same, and so has the number of instructions that retired.
//
// The guest has its code at at, data that it may write in the page at
// 0x2000, a read-only page at 0x3000 and its stack at the top of the page
// at 0x4000. RDX, RSI and RDI point into the data, RBP and RSP into the
// stack. A snippet ends at the HLT that the test appends, which no user
// program may run.
var snippets = []struct {
	name string
	at   uint64
	code string
	// Guest pages that are executable and writable at once.
	rwx bool
	// The event that ends the snippet, if not the HLT's.
	event uint64
	// The snippet ends with flags that its instructions leave undefined,
	// or with a trap of an instruction that leaves them all undefined:
	// the two need not agree on them.
	undefined bool
	// ARM64 currently interprets every instruction in a VEX-only snippet.
	vexOnly bool
}{
	{name: "registers without a host register", code: `
		49 89 c2  4d 01 d3  4d 89 dd  49 ff c6  4d 31 ff  4c 89 e8  4d 0f af f5
		4d 87 d3  4c 89 d1  4d 85 f6  41 0f 94 c5  4d 0f 44 fe  49 f7 de  4d 11 f7
		41 80 c5 7f  45 0f b6 dd  4d 63 f3  49 0f cf  41 b7 12  66 41 bd 34 12
		49 c7 c6 ff ff ff ff  49 bf 88 77 66 55 44 33 22 11  4d 0f a4 fe 07
		4d 0f c1 fa  4d 0f b1 d3  49 d3 e5  49 c1 ee 03  4c 0f ab d1`, undefined: true},
	{name: "the stack pointer as a register", code: `
		48 89 e0  48 83 ec 28  48 8d 5c 24 10  48 01 e3  48 39 e0  40 0f 95 c6
		48 8d 64 24 28  48 94  48 94  4c 8d 14 24  49 89 e3  4c 89 dc`},
	{name: "high bytes", code: `
		88 e0  00 fc  86 e3  d0 e4  0f b6 cc  f6 c4 55  0f 94 c5  fe c6  38 f1
		88 22  8a 6a 10  00 32  88 76 02  8a 67 01  3a 2a  84 37  86 62 03`},
	{name: "loads and stores", code: `
		48 89 02  48 8b 0a  4c 89 52 08  4c 8b 5a 08  4e 8d 34 12  41 bb 40 00 00 00  42 89 04 1a
		66 89 4a 10  0f b7 5a 10  48 0f be 42 03  48 03 42 08  48 29 4a 18
		48 83 42 20 7f  f0 48 0f c1 4a 28  48 87 5a 30  f0 0f b1 4a 38
		c6 42 40 a5  48 c7 42 48 78 56 34 12  48 f7 5a 50  48 ff 4a 58
		48 0f ba 6a 60 05  0f 92 42 68  48 0f af 42 08  48 0f a3 c1
		4d 8b 2c 24  4d 89 6c 24 f8  4f 8d 7c 2d 00  4c 89 3c 24`, undefined: true},
	{name: "addresses from the pc", at: 0x40, code: `
		48 8b 05 b9 1f 00 00  48 89 05 ba 1f 00 00  48 8d 0d f2 ff ff ff
		8d 15 05 00 00 00  4c 8d 15 00 00 00 00  83 05 a0 1f 00 00 07`},
	{name: "the stack", code: `
		50  41 52  41 5b  5b  6a 85  59  68 78 56 34 12  41 5d  ff 32  58
		ff 72 08  41 5e  54  5e  48 83 ec 10  48 89 e5  55  c9  9c 58`},
	{name: "BMI behind a VEX prefix", code: `
		c4 e2 70 f2 c3  c4 42 90 f2 f6  c4 c2 a8 f2 c5  c4 e2 f0 f3 cb  c4 c2 10 f3 d6  c4 e2 a0 f3 1a
		c4 e2 e8 f7 c1  c4 42 e1 f7 d5  c4 c2 fa f7 c7  c4 62 f3 f7 12  c4 43 fb f0 f5 11  c4 e3 7b f0 02 07
		c4 62 e3 f6 f1  c4 62 8b f6 6a 08  c4 e2 d2 f5 c1  c4 42 ab f5 de  c4 e2 e0 f5 02  c4 42 a0 f5 fd
		c4 42 a8 f2 ea  c4 e2 68 f5 0a`, undefined: true, vexOnly: true},
	{name: "runs of pushes and pops", code: `
		48 39 c0  50  41 52  6a 85  53  41 55  68 78 56 34 12  41 54  55
		0f 94 c1  5d  41 5c  5b  41 5e  5f  41 5b  41 5a  58  0f 94 c5
		e8 0d 00 00 00  0f 92 c2  e8 11 00 00 00  eb 1e  90 90 90
		53  41 56  48 83 c3 01  f9  41 5e  5b  c3
		55  48 89 e5  41 57  48 83 ec 08  f8  c9  c2 00 00`},
	{name: "calls, returns and the flags across them", code: `
		48 39 c0  e8 05 00 00 00  0f 94 c1  eb 08  0f 94 c3  48 83 e8 01  c3
		48 8d 35 06 00 00 00  ff d6  eb 06  90 90  0f 92 c2  c3
		48 8d 05 0b 00 00 00  48 89 02  ff 12  eb 06  90 90 90 90  f9  c3  0f 92 c6`},
	{name: "branches", code: `
		b9 64 00 00 00  48 01 c8  48 ff c9  75 f8
		48 85 c0  78 02  74 03  48 ff c3  72 04  48 83 c3 02  7f 00  0f 8e 03 00 00 00  48 ff c7
		48 8d 0d 04 00 00 00  ff e1  0f 0b  48 ff c6`},
	{name: "division", code: `
		48 83 cb 01  83 c9 01  83 0f 01
		31 d2  48 f7 f3  48 99  48 f7 fb  31 d2  f7 f1  99  f7 3f  31 d2  48 f7 37
		48 83 c8 01  48 99  48 f7 f8  48 83 c8 01  31 d2  48 f7 f0`, undefined: true},
	{name: "division by zero", code: `31 d2  31 db  48 f7 f3`, event: fpe, undefined: true},
	{name: "a quotient that does not fit", code: `48 c7 c2 ff ff ff 7f  bb 02 00 00 00  48 f7 f3`, event: fpe, undefined: true},
	{name: "SSE", code: `
		f3 0f 6f 02  66 0f fc c1  0f 29 42 20  66 48 0f 7e c0  f2 49 0f 2a d2
		66 0f c5 c8 03  66 0f 70 d9 1b  66 45 0f 7e c3  f2 0f 58 d3  66 0f 2f d3
		0f 97 c3  f2 4c 0f 2c f2  66 0f d6 5a 40  f3 0f 7e 62 40  66 0f 3a 16 4a 50 02
		66 0f 3a 22 6a 50 01  0f 12 72 08  0f 17 72 60  66 0f 3a 63 02 0c
		f3 0f 10 3a  f3 0f 11 7a 70  66 0f ef 42 20  66 44 0f 6f 4a 20  66 45 0f 73 d9 04
		66 4c 0f 6e d0  f3 45 0f e6 da  66 0f 50 c2  66 0f d7 f3`},
	{name: "an unaligned operand of an instruction that wants it aligned", code: `48 ff c0  66 0f fc 42 01`, event: gpf},
	{name: "strings", code: `
		b9 14 00 00 00  f3 48 ab  48 8d 72 08  48 8d 7a 78  b9 32 00 00 00  f3 a4
		48 8d 72 10  48 8d 7a 11  b9 20 00 00 00  f3 a4  b9 03 00 00 00  f3 ab  aa  a4  ac`},
	{name: "strings that the host runs", code: `
		48 39 c0  b9 14 00 00 00  f3 48 ab  0f 94 c3  48 8d 72 08  48 8d 7a 78  b9 32 00 00 00  f3 a4
		48 8d 72 10  48 8d 7a 11  b9 20 00 00 00  f3 a4  b9 03 00 00 00  f3 ab  31 c9  f3 48 a5
		b9 05 00 00 00  66 f3 ab  b9 04 00 00 00  f3 48 a5  0f 94 c7
		48 8d 7a 40  48 8d b2 f0 0f 00 00  b9 04 00 00 00  f3 48 a5
		bf f0 2f 00 00  b9 02 00 00 00  f3 48 ab`},
	{name: "a fill that reaches a page which may not be written", code: `bf f0 2f 00 00  b9 04 00 00 00  f3 48 ab`, event: fault},
	{name: "an instruction that ends in the next page", at: 0xff0, code: `
		48 ff c0  48 ff c3  48 ff c1  48 ff c6  48 ff c7  48 b8 88 77 66 55 44 33 22 11  48 01 c3`},
	{name: "a jump that ends in the next page", at: 0xff6, code: `
		48 ff c0  48 ff c3  48 39 c0  0f 84 03 00 00 00  48 ff c1  48 ff c6`},
	{name: "a segment base", code: `
		64 48 8b 04 25 10 00 00 00  64 48 89 0c 25 18 00 00 00  64 48 03 5e 08  65 8a 0c 25 01 00 00 00`},
	{name: "code that writes code", at: 0x1000, rwx: true, code: `
		b9 03 00 00 00  bb 00 00 00 00  83 c3 01  80 05 f8 ff ff ff 01  48 ff c9  75 f1`},
	// Among several CPUs (ROOMETTE_TEST_SHARED) these are the host's atomic
	// instructions on an ARM64 host: of each size, with PUSHF after them
	// for their flags; a CMPXCHG that stores and one that does not; BTS,
	// BTR and BTC; one misaligned of each kind, which the interpreter
	// does; and the stack's barrier.
	{name: "locked instructions", code: `
		f0 48 01 02  9c  f0 48 83 42 08 05  9c  f0 29 4a 10  9c  f0 66 21 5a 12  9c  f0 08 62 14  9c
		f0 48 31 72 18  9c  f0 48 ff 42 20  9c  f0 ff 4a 24  9c  f0 48 f7 52 28  48 87 42 30
		f0 48 0f c1 4a 38  9c  f0 48 0f b1 5a 40  9c  48 8b 42 48  f0 48 0f b1 5a 48  9c
		f0 0f b0 62 50  9c  f0 48 01 42 59  9c  f0 48 83 0c 24 00  9c  f0 66 ff 4a 60  9c
		f0 86 62 68  f0 66 0f c1 5a 6a  9c  f0 48 0f ba 6a 70 05  9c  f0 0f ba 72 78 1f  9c
		f0 48 0f ba 7e 08 3f  9c  f0 0f ba 6a 7d 03  9c`},
	{name: "a store to a page that may not be written", code: `48 89 e0  48 a3 00 30 00 00 00 00 00 00  48 89 04 25 08 30 00 00`, event: fault},
	{name: "a load from no page", code: `48 ff c0  48 8b 04 25 00 80 00 00`, event: fault},
	{name: "a load that spans two pages", code: `48 ff c3  48 8b 04 25 fc 2f 00 00  0f 10 04 25 f8 2f 00 00  48 03 04 25 f9 2f 00 00`},
	{name: "a system call", code: `b8 27 00 00 00  0f 05`, event: syscall},
	{name: "pops to memory and to the stack pointer", code: `
		48 89 e5  50  53  48 8f 44 24 10  8f 02  48 8d 42 40  50  5c  48 8b 1c 24  48 89 ec
		48 8d 44 24 f0  50  48 8f 04 24  48 89 ec`},
	{name: "the control and status of SSE", code: `
		0f ae 5a 10  8b 42 10  25 ff 9f ff ff  0d 00 60 00 00  89 42 14  0f ae 52 14  f2 0f 2d c3
		0f ae 52 10  f2 0f 2d cb`},
	{name: "exceptions of SSE that are not masked", code: `c7 02 00 1f 00 00  0f ae 12  48 ff c0`},
	{name: "bits of MXCSR that no processor has", code: `c7 02 80 1f 01 00  0f ae 12`, event: gpf},
	{name: "prefixes that pad", code: `
		66 48 8d 3d 10 00 00 00  66 66 48 e8 03 00 00 00  eb 05  90  66 48 c3  90  66 48 50  66 48 5b
		0f ae 3a  66 0f ae 7a 40  0f ae 7c 24 08`},
	{name: "pushes and pops across two pages of the stack", code: `
		48 8d 62 10  48 89 e5  50  53  51  52  56  57  41 50  41 51
		41 5a  41 5b  5f  5e  5a  59  5b  58  e8 05 00 00 00  48 89 ec  eb 09  55  41 54  41 5c  5d  c3  90  90`, rwx: true},
}

// snippetCPU makes a CPU with the snippet's code and with data that seed
// decides.
func snippetCPU(t *testing.T, native bool, at uint64, code []byte, rwx bool, seed uint64) (*CPU, *testMemory, *registers) {
	c, m, r := testCPU(t)
	if native {
		c.EnableNative()
		if c.eng == nil || !c.eng.ready() {
			t.Skip("executable memory unavailable")
		}
	}
	if rwx {
		m.access[1] = 7
	}
	rng := rand.New(rand.NewPCG(seed, 1))
	for i := range m.page[2] {
		m.page[2][i] = byte(rng.Uint32())
		m.page[3][i] = byte(rng.Uint32())
		m.page[4][i] = byte(rng.Uint32())
	}
	for i, b := range append(code, 0xf4) {
		p := at + uint64(i)
		m.page[p>>12][p&4095] = b
	}
	return c, m, r
}

// maskExceptionFlags clears the exception flags of SSE in MXCSR of an
// interpreter and a translator that are compared, except on an x86-64 host:
// there translated code runs the instructions of SSE themselves and has
// the processor's flags, which the interpreter has to have too. Translated
// code on an ARM64 host does not keep all of them.
func maskExceptionFlags(ri, rn *registers) {
	if runtime.GOARCH != "amd64" {
		ri.mxcsr &^= 0x3f
		rn.mxcsr &^= 0x3f
	}
}

// snippetRegisters sets the registers that a snippet starts from.
func snippetRegisters(r *registers, at, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 2))
	for i := range r.gpr {
		r.gpr[i] = rng.Uint64()
		if seed%3 == 0 {
			r.gpr[i] = uint64(int64(int8(r.gpr[i])))
		}
	}
	for i := range r.zmm {
		for j := range 16 {
			r.zmm[i][j] = byte(rng.Uint32())
		}
	}
	// Two doubles of ordinary size in the registers that the floating
	// point of the snippets reads.
	le.PutUint64(r.zmm[2][:], 0x4059000000000000)
	le.PutUint64(r.zmm[3][:], 0x3ff8000000000000)
	r.gpr[2], r.gpr[6], r.gpr[7] = 0x2000, 0x2080, 0x2100
	r.gpr[4], r.gpr[5], r.gpr[12] = 0x4f00, 0x4f80, 0x2400
	r.fsBase, r.gsBase = 0x2200, 0x2300
	r.mxcsr = 0x1f80
	r.flags = 0x202 | seed&1
	r.rip = at
	r.xcr0 = taskXCR0()
}

func TestTranslatorMatchesInterpreter(t *testing.T) {
	for _, s := range snippets {
		t.Run(s.name, func(t *testing.T) {
			code, err := hex.DecodeString(strings.Join(strings.Fields(s.code), ""))
			if err != nil {
				t.Fatal(err)
			}
			want := s.event
			if want == 0 {
				want = gpf
			}
			for seed := range uint64(6) {
				ci, mi, ri := snippetCPU(t, false, s.at, code, s.rwx, seed)
				cn, mn, rn := snippetCPU(t, true, s.at, code, s.rwx, seed)
				// Twice: the second time the blocks are there, and what
				// the first left in memory is what the second starts from.
				for round := range 2 {
					snippetRegisters(ri, s.at, seed)
					snippetRegisters(rn, s.at, seed)
					ei, en := run(ci, 100000), run(cn, 100000)
					if ei != want {
						t.Fatalf("seed %d round %d: the interpreter ended with event %d at %#x for address %#x, not %d", seed, round, ei, ri.rip, le.Uint64(ci.ram[48:]), want)
					}
					if en != ei {
						t.Fatalf("seed %d round %d: event %d at %#x, the interpreter's is %d at %#x", seed, round, en, rn.rip, ei, ri.rip)
					}
					maskExceptionFlags(ri, rn)
					if s.undefined {
						ri.flags &^= ArithmeticFlags
						rn.flags &^= ArithmeticFlags
					}
					if *ri != *rn {
						for g := range ri.gpr {
							if ri.gpr[g] != rn.gpr[g] {
								t.Errorf("register %d: %#x, the interpreter's is %#x", g, rn.gpr[g], ri.gpr[g])
							}
						}
						for x := range ri.zmm {
							if ri.zmm[x] != rn.zmm[x] {
								t.Errorf("ymm%d: %x, the interpreter's is %x", x, rn.zmm[x], ri.zmm[x])
							}
						}
						t.Fatalf("seed %d round %d: rip %#x flags %#x mxcsr %#x, the interpreter's are %#x %#x %#x",
							seed, round, rn.rip, rn.flags, rn.mxcsr, ri.rip, ri.flags, ri.mxcsr)
					}
					if mi.page != mn.page {
						for p := range mi.page {
							for i := range mi.page[p] {
								if mi.page[p][i] != mn.page[p][i] {
									t.Fatalf("seed %d round %d: memory at %#x is %#x, the interpreter's is %#x", seed, round, p<<12|i, mn.page[p][i], mi.page[p][i])
								}
							}
						}
					}
					if string(ci.ram[24:64]) != string(cn.ram[24:64]) {
						t.Fatalf("seed %d round %d: budget, count and event %x, the interpreter's are %x", seed, round, cn.ram[24:64], ci.ram[24:64])
					}
				}
				if cn.NativeInstructions == 0 && !(s.vexOnly && runtime.GOARCH == "arm64") {
					t.Fatal("nothing ran translated")
				}
				ci.Close()
				cn.Close()
			}
		})
	}
}
