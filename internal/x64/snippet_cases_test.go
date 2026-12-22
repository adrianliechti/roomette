//go:build amd64 || arm64

package x64

import (
	"encoding/hex"
	"runtime"
	"strings"
	"testing"
)

// snippetsMayInterpret says that a snippet may run on the interpreter
// alone, as one of VEX instructions only does on an ARM64 host.
var snippetsMayInterpret bool

// snippet runs code on the interpreter and on the translator like
// TestTranslatorMatchesInterpreter does, and reports the first difference.
// undefined says that the flags at the end are not compared.
func snippet(t *testing.T, at uint64, src string, rwx, undefined bool, event uint64) {
	t.Helper()
	code, err := hex.DecodeString(strings.Join(strings.Fields(src), ""))
	if err != nil {
		t.Fatal(err)
	}
	want := event
	if want == 0 {
		want = gpf
	}
	for seed := range uint64(6) {
		ci, mi, ri := snippetCPU(t, false, at, code, rwx, seed)
		cn, mn, rn := snippetCPU(t, true, at, code, rwx, seed)
		for round := range 2 {
			snippetRegisters(ri, at, seed)
			snippetRegisters(rn, at, seed)
			ei, en := run(ci, 100000), run(cn, 100000)
			if ei != want {
				t.Fatalf("seed %d round %d: the interpreter ended with event %d at %#x, not %d", seed, round, ei, ri.rip, want)
			}
			if en != ei {
				t.Fatalf("seed %d round %d: event %d at %#x, the interpreter's is %d at %#x", seed, round, en, rn.rip, ei, ri.rip)
			}
			maskExceptionFlags(ri, rn)
			if undefined {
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
		if cn.NativeInstructions == 0 && !snippetsMayInterpret {
			t.Fatal("nothing ran translated")
		}
		ci.Close()
		cn.Close()
	}
}

// SHLD/SHRD by an immediate of 32 on a 32- or 16-bit operand is a shift by
// zero (the count is masked to five bits) and leaves every flag alone, and
// the look at the table for the load before it has to keep the flags that
// SETE reads.
func TestSnippetShldBy32KeepsFlags(t *testing.T) {
	// cmp rax,rax; mov ecx,[rdx]; shld ecx,edx,32; sete bl
	snippet(t, 0, `48 39 c0  8b 0a  0f a4 d1 20  0f 94 c3`, false, false, 0)
}

func TestSnippetShrdBy32KeepsFlags16(t *testing.T) {
	// cmp rax,rax; mov ecx,[rdx]; shrd cx,dx,32; sete bl
	snippet(t, 0, `48 39 c0  8b 0a  66 0f ac d1 20  0f 94 c3`, false, false, 0)
}

// A byte shift with a REX.W prefix is still a byte shift, whose count is
// masked to five bits, although x86asm says that its data is 64 bits.
func TestSnippetRexWByteShiftKeepsFlags(t *testing.T) {
	// cmp rax,rax; mov ecx,[rdx]; REX.W shl al,0x20; sete bl
	snippet(t, 0, `48 39 c0  8b 0a  48 c0 e0 20  0f 94 c3`, false, false, 0)
}

func TestSnippetRexWByteShiftNoLoad(t *testing.T) {
	// The same without the load: the host keeps the flags itself.
	snippet(t, 0, `48 39 c0  48 c0 e0 20  0f 94 c3`, false, false, 0)
}

// Memory operands whose base and index have no host register: the random
// programs only ever use one as an index.
func TestSnippetHomedBase(t *testing.T) {
	snippet(t, 0, `
		4c 8d 02  4c 8d 4a 10  4d 31 db  49 8b 40 08  4b 89 44 99 04  4f 8b 7c 99 08
		4d 03 38  4d 87 38  4c 8b 34 24  4f 8d 34 30  41 ff 70 08  41 8f 01
		4d 0f c1 79 18  41 80 40 07 05  43 0f b6 0c 18  4f 0f af 3c 19
		f2 41 0f 2a 01  66 41 0f 6f 41 20  41 0f 11 49 30
		c4 c2 f8 f7 00  c4 42 a3 f5 31  4d 0f 44 30  41 0f 94 41 40`, false, true, 0)
}

// Push, pop, call and jump through pc-relative and segment-based operands.
func TestSnippetPushPopRipSeg(t *testing.T) {
	snippet(t, 0x40, `
		ff 35 ba 1f 00 00  8f 05 bc 1f 00 00  64 ff 34 25 10 00 00 00  65 8f 04 25 20 00 00 00
		48 8d 05 0c 00 00 00  64 48 89 04 25 30 00 00 00  64 ff 14 25 30 00 00 00  48 ff c3`, false, false, 0)
}

// Repeated stores and copies that reach exactly to the end of a page, and
// one that goes past it.
func TestSnippetRepBounds(t *testing.T) {
	snippet(t, 0, `
		48 39 c0  bf 00 20 00 00  b9 00 02 00 00  f3 48 ab  bf f8 2f 00 00  b9 01 00 00 00  f3 48 ab
		be 00 30 00 00  bf 00 28 00 00  b9 00 08 00 00  f3 a4
		be 00 38 00 00  bf 00 20 00 00  b9 00 02 00 00  f3 48 a5  0f 94 c3
		be 00 38 00 00  bf 00 20 00 00  b9 01 01 00 00  f3 48 a5  0f 94 c7`, false, false, 0)
}

// Instructions that end in the next page: one that is pc-relative, a call
// and a run of pushes.
func TestSnippetTailRipRel(t *testing.T) {
	snippet(t, 0xff9, `48 ff c0  48 8b 05 fd 0f 00 00  48 03 05 fe 0f 00 00`, false, false, 0)
}

func TestSnippetTailCall(t *testing.T) {
	// call the next instruction, which pops its own address
	snippet(t, 0xffc, `e8 00 00 00 00  58  48 ff c3`, false, false, 0)
}

func TestSnippetTailPushRun(t *testing.T) {
	snippet(t, 0xffd, `50  53  41 52  41 5b  5b  58`, false, false, 0)
}

// Runs of pops and of pushes that span two pages, with flags that are read
// after them.
func TestSnippetRunsAcrossPagesFlags(t *testing.T) {
	snippet(t, 0, `48 39 c0  48 8d a2 f0 1f 00 00  58  59  5e  5f  0f 94 c3`, false, false, 0)
	snippet(t, 0, `48 39 c0  48 8d 62 10  50  53  51  52  0f 94 c3  48 83 f8 01  41 5a  41 5b  5d  5e  0f 92 c1`, true, false, 0)
}

// Accesses through one register that do not change it share one look at
// the table (groups.go). These are the ways that can go wrong.
func TestSnippetGroups(t *testing.T) {
	t.Run("bytes in two pages", func(t *testing.T) {
		// lea rdx,[rdx+0xff8]; mov rax,[rdx]; mov rbx,[rdx+8]; add rax,rbx;
		// mov [rdx],rax; mov rcx,[rdx+4]; sete dil
		snippet(t, 0, `48 8d 92 f8 0f 00 00  48 8b 02  48 8b 5a 08  48 01 d8  48 89 02  48 8b 4a 04  40 0f 94 c7`, false, false, 0)
	})
	t.Run("flags that are read between the accesses", func(t *testing.T) {
		// cmp rax,rbx; mov rcx,[rsp+8]; mov rsi,[rsp+16]; sete al;
		// adc rdi,[rsp+24]; setc bl; mov [rsp+32],rdi; seto dl
		snippet(t, 0, `48 39 d8  48 8b 4c 24 08  48 8b 74 24 10  0f 94 c0  48 13 7c 24 18  0f 92 c3  48 89 7c 24 20  0f 90 c2`, false, false, 0)
	})
	t.Run("a register that changes", func(t *testing.T) {
		// mov rax,[rsi]; add rsi,0x800; mov rbx,[rsi+8]; mov rcx,[rsi+16];
		// mov sil,5; mov r8,[rsi]; mov r9,[rsi+8]; xchg rsi,rdi; mov r10,[rsi+8];
		// mov r11,[rsi]; mov esi,esi; mov r12,[rsi+16]
		snippet(t, 0, `48 8b 06  48 81 c6 00 08 00 00  48 8b 5e 08  48 8b 4e 10  40 b6 05  4c 8b 06  4c 8b 4e 08
			48 87 f7  4c 8b 56 08  4c 8b 1e  89 f6  4c 8b 66 10`, false, false, 0)
	})
	t.Run("a page with code", func(t *testing.T) {
		// lea rbx,[rip-7]; mov ecx,3; mov al,[rbx+0x30]; mov [rbx+0x31],al;
		// add byte [rbx+0x32],1; dec ecx; jnz back
		snippet(t, 0x1000, `48 8d 1d f9 ff ff ff  b9 03 00 00 00  8a 43 30  88 43 31  80 43 32 01  ff c9  75 f2`, true, false, 0)
	})
	t.Run("a fault in the second page", func(t *testing.T) {
		// mov rax,[rsp+8]; mov rbx,[rsp+0x10]; add rax,rbx; mov rcx,[rsp+0x108]
		snippet(t, 0, `48 8b 44 24 08  48 8b 5c 24 10  48 01 d8  48 8b 8c 24 08 01 00 00`, false, false, fault)
	})
	t.Run("more groups than places", func(t *testing.T) {
		snippet(t, 0, `48 8b 02  48 8b 1e  48 8b 0f  4c 8b 04 24  4c 8b 4d 00  4c 8b 52 08  4c 8b 5e 08
			4c 8b 67 08  4c 8b 6c 24 08  4c 8b 75 08  48 03 02  48 03 1e  48 03 0f  4c 03 04 24  4c 03 4d 00`, false, false, 0)
	})
	t.Run("registers that change by constants", func(t *testing.T) {
		// mov rax,[rsi]; add rsi,8; mov rbx,[rsi]; mov rdi,rsi; sub rdi,4;
		// mov rcx,[rdi]; lea r8,[rdi+0x10]; mov [r8-8],rcx; inc r8;
		// mov r9,[r8]; dec rsi; mov r10,[rsi]
		snippet(t, 0, `48 8b 06  48 83 c6 08  48 8b 1e  48 89 f7  48 83 ef 04  48 8b 0f  4c 8d 47 10  49 89 48 f8
			49 ff c0  4d 8b 08  48 ff ce  4c 8b 16`, false, false, 0)
	})
	t.Run("a register that a 32-bit instruction changes", func(t *testing.T) {
		// mov rax,[rsi]; add esi,8; mov rbx,[rsi]; mov edi,esi; mov rcx,[rdi+8];
		// lea r8d,[rsi-8]; mov r9,[r8]
		snippet(t, 0, `48 8b 06  83 c6 08  48 8b 1e  89 f7  48 8b 4f 08  44 8d 46 f8  4d 8b 08`, false, false, 0)
	})
	t.Run("a frame", func(t *testing.T) {
		// push rbp; mov rbp,rsp; push rbx; push r12; sub rsp,0x20;
		// mov [rsp+8],rax; mov [rbp-0x20],rcx; mov rbx,[rsp+8]; mov r12,[rbp+8];
		// push 5; push rsp; pop rdx; pop rsi; add rsp,0x20; pop r12; pop rbx; leave
		snippet(t, 0, `55  48 89 e5  53  41 54  48 83 ec 20  48 89 44 24 08  48 89 4d e0  48 8b 5c 24 08  4c 8b 65 08
			6a 05  54  5a  5e  48 83 c4 20  41 5c  5b  c9`, true, false, 0)
	})
	t.Run("a frame in two pages", func(t *testing.T) {
		// The same with the stack at the start of a page (lea rsp,[rdx+0x10])
		// and flags that are read after it: cmp rax,rcx first, setb dil last,
		// and lea for the arithmetic.
		snippet(t, 0, `48 8d 62 10  48 39 c8  55  48 89 e5  53  41 54  48 8d 64 24 e0  48 89 44 24 08
			48 89 4d e0  48 8b 5c 24 08  4c 8b 65 08  6a 05  54  5e  5e  48 8d 64 24 20  41 5c  5b  5d  40 0f 92 c7`, true, false, 0)
	})
	t.Run("pops into the stack pointer", func(t *testing.T) {
		// push rcx; push rsp; pop rsp; pop rbx; mov rax,[rsp-8]; push rsi; mov rdi,[rsp]
		snippet(t, 0, `51  54  5c  5b  48 8b 44 24 f8  56  48 8b 3c 24`, true, false, 0)
	})
	t.Run("an index", func(t *testing.T) {
		// mov ecx,2; mov rax,[rsi+rcx*8]; add rax,[rsi+rcx*8+8]; add rcx,2;
		// mov [rsi+rcx*8],rax; mov rbx,[rsi+rcx*4]; inc ecx; mov rdi,[rsi+rcx*8-8]
		snippet(t, 0, `b9 02 00 00 00  48 8b 04 ce  48 03 44 ce 08  48 83 c1 02  48 89 04 ce  48 8b 1c 8e  ff c1  48 8b 7c ce f8`, false, false, 0)
	})
	t.Run("the instruction's own address", func(t *testing.T) {
		// mov eax,[rip+0x1020]; add eax,[rip+0x1024]; cmp byte [rip+0x1020],0;
		// mov [rip+0x1028],eax; add ecx,[rip+0xfe0], which is in the page before
		snippet(t, 0x1000, `8b 05 20 10 00 00  03 05 24 10 00 00  80 3d 20 10 00 00 00  89 05 28 10 00 00  03 0d e0 0f 00 00`, false, false, 0)
	})
	t.Run("vectors", func(t *testing.T) {
		// movups xmm0,[rsp+16]; movsd [rsp+32],xmm1; addsd xmm1,[rsp+40]; movq rax,xmm1; mov rbx,[rsp+16]
		snippet(t, 0, `0f 10 44 24 10  f2 0f 11 4c 24 20  f2 0f 58 4c 24 28  66 48 0f 7e c8  48 8b 5c 24 10`, false, false, 0)
	})
	t.Run("a loop", func(t *testing.T) {
		// mov ecx,50; again: mov rax,[rsp+8]; add rax,[rsp+16]; mov [rsp+8],rax;
		// add qword [rsp+24],1; dec ecx; jnz again
		snippet(t, 0, `b9 32 00 00 00  48 8b 44 24 08  48 03 44 24 10  48 89 44 24 08  48 83 44 24 18 01  ff c9  75 e9`, false, false, 0)
	})
}

// Rounding upwards, and denormals as zero, that LDMXCSR may set and that
// translated code then runs with.
func TestSnippetMXCSRModes(t *testing.T) {
	snippet(t, 0, `c7 02 c0 5f 00 00  0f ae 12  f2 0f 5e d3  b8 01 00 00 00  66 48 0f 6e e0  f2 0f 58 e4`, false, false, 0)
}

func TestSnippetMXCSRFlushToZero(t *testing.T) {
	// FTZ alone: a product too small for a normal double.
	snippet(t, 0, `c7 02 80 9f 00 00  0f ae 12  48 b8 00 00 00 00 00 00 10 00  66 48 0f 6e e0
		48 b8 00 00 00 00 00 00 e0 3f  66 48 0f 6e e8  f2 0f 59 e5`, false, false, 0)
}

// Budgets that run out inside translated code: the count, the registers and
// where the program stopped are the interpreter's, for every budget.
func TestBudgets(t *testing.T) {
	codes := []string{
		// A loop of three instructions a hundred times, with a branch
		// that is taken out of a block.
		`b9 64 00 00 00  48 01 c8  48 ff c9  75 f8  48 85 c0  78 02  74 03  48 ff c3  72 04  48 83 c3 02  7f 00  48 ff c7`,
		// Calls and returns, with an adc that needs the carry the other way.
		`b9 30 00 00 00  48 01 c8  e8 08 00 00 00  48 ff c9  75 f3  eb 07  90  48 11 d8  f9  c3  48 ff c6`,
		// A copy loop with a load and store that miss the table.
		`b9 40 00 00 00  48 8b 02  48 01 c3  48 89 5a 08  48 83 c2 08  48 ff c9  75 ee`,
	}
	for ci, code := range codes {
		b, err := hex.DecodeString(strings.Join(strings.Fields(code), ""))
		if err != nil {
			t.Fatal(err)
		}
		for left := uint64(60); left < 520; left += 7 {
			c0, m0, r0 := snippetCPU(t, false, 0, b, false, 2)
			c1, m1, r1 := snippetCPU(t, true, 0, b, false, 2)
			snippetRegisters(r0, 0, 2)
			snippetRegisters(r1, 0, 2)
			// Two runs: the second with the blocks there.
			for round := range 3 {
				e0, e1 := run(c0, left), run(c1, left)
				if runtime.GOARCH != "arm64" {
					// The flags that nothing reads any more are the
					// interpreter's only on ARM64 hosts.
					r0.flags &^= ArithmeticFlags
					r1.flags &^= ArithmeticFlags
				}
				if e0 != e1 || *r0 != *r1 || m0.page != m1.page || string(c0.ram[24:64]) != string(c1.ram[24:64]) {
					t.Fatalf("code %d budget %d round %d: event %d rip %#x flags %#x, interpreter %d %#x %#x; ram %x vs %x",
						ci, left, round, e1, r1.rip, r1.flags, e0, r0.rip, r0.flags, c1.ram[24:64], c0.ram[24:64])
				}
			}
			c0.Close()
			c1.Close()
		}
	}
}

// SHLD and SHRD by CL, of every count that matters, to registers and to
// memory, and the flags that they define: AF never, OF for a count of one.
func TestSnippetDoubleShiftCL(t *testing.T) {
	for _, count := range []string{"00", "01", "02", "1f", "20", "21", "3f", "40", "ff"} {
		// mov cl,count; shld rax,rbx,cl; setc dl; sets bl; shrd ebx,esi,cl;
		// setc al; setz ah; shld [rsp+8],rdi,cl; shrd [rsp+16],ebp,cl;
		// setc ch; mov rsi,[rsp+8]
		snippet(t, 0, "b1 "+count+`  48 0f a5 d8  0f 92 c2  0f 98 c3  0f ad f3  0f 92 c0  0f 94 c4
			48 0f a5 7c 24 08  0f ad 6c 24 10  0f 92 c5  48 8b 74 24 08`, false, true, 0)
	}
	// By one: mov cl,1; shld rax,rbx,cl; seto dl; shrd ebx,esi,cl; seto dh
	snippet(t, 0, `b1 01  48 0f a5 d8  0f 90 c2  0f ad f3  0f 90 c6`, false, true, 0)
}

// FNSTCW and FLDCW: the control word that x87 instructions, which the
// interpreter runs, then round with.
func TestSnippetControlWord(t *testing.T) {
	// fnstcw [rsp+8]; mov ax,[rsp+8]; or ah,0x0c (toward zero);
	// mov [rsp+10],ax; fldcw [rsp+10]; fnstcw [rsp+12]; fld qword [rsp+16];
	// fistp dword [rsp+24]; mov ebx,[rsp+24]; fldcw [rsp+8]
	snippet(t, 0, `d9 7c 24 08  66 8b 44 24 08  80 cc 0c  66 89 44 24 0a  d9 6c 24 0a  d9 7c 24 0c
		dd 44 24 10  db 5c 24 18  8b 5c 24 18  d9 6c 24 08`, false, false, 0)
}

// evexGroupSnippets are accesses of AVX-512 through one register, which
// share a look at the table like any others: in one page, in two, and
// with a fault at the third access, which the first's look does not see.
var evexGroupSnippets = []struct {
	name, code string
	event      uint64
}{
	// vmovdqu64 ymm17,[rdx+0x20]; vpminub ymm18,ymm17,[rdx+0x40]; vpaddb ymm19,ymm18,[rdx+0x60];
	// vmovdqu64 [rdx+0x80],ymm19; vptestnmb k1,ymm19,ymm19; kmovd eax,k1; mov rbx,[rdx+0x80]
	{"one page", `62 e1 fe 28 6f 4a 01  62 e1 75 20 da 52 02  62 e1 6d 20 fc 5a 03  62 e1 fe 28 7f 5a 04
		62 b2 66 20 26 cb  c5 fb 93 c1  48 8b 9a 80 00 00 00`, 0},
	// lea rdx,[rdx+0xfe0]; vmovdqu64 ymm17,[rdx]; vpaddb ymm19,ymm17,[rdx+0x20]; vmovdqu64 [rdx-0x20],ymm19
	{"two pages", `48 8d 92 e0 0f 00 00  62 e1 fe 28 6f 0a  62 e1 75 20 fc 5a 01  62 e1 fe 28 7f 5a ff`, 0},
	// vmovdqu64 ymm17,[rsp+0x20]; vpaddb ymm19,ymm17,[rsp+0xc0]; vmovdqu64 ymm20,[rsp+0x100]
	{"a fault in the second page", `62 e1 fe 28 6f 4c 24 01  62 e1 75 20 fc 5c 24 06  62 e1 fe 28 6f 64 24 08`, fault},
}

func TestSnippetEVEXGroups(t *testing.T) {
	withV4(t)
	for _, s := range evexGroupSnippets {
		t.Run(s.name, func(t *testing.T) { snippet(t, 0, s.code, false, false, s.event) })
	}
}

// MOV of RAX from and to an address of 64 bits that the instruction has, in
// every size, and with flags that are read after it.
func TestSnippetAbsoluteAddresses(t *testing.T) {
	// cmp rax,rbx; mov rax,[0x2010]; mov [0x2020],rax; mov eax,[0x2014];
	// mov [0x2030],eax; setc bl; mov ax,[0x2011]; mov [0x2041],ax;
	// mov al,[0x2013]; mov [0x2053],al
	snippet(t, 0, `48 39 d8  48 a1 10 20 00 00 00 00 00 00  48 a3 20 20 00 00 00 00 00 00  a1 14 20 00 00 00 00 00 00
		a3 30 20 00 00 00 00 00 00  0f 92 c3  66 a1 11 20 00 00 00 00 00 00  66 a3 41 20 00 00 00 00 00 00
		a0 13 20 00 00 00 00 00 00  a2 53 20 00 00 00 00 00 00`, false, false, 0)
	// mov rbx,[rsi]; mov rax,[0x2ffc], over the end of a page; adc rbx,rax
	snippet(t, 0, `48 8b 1e  48 a1 fc 2f 00 00 00 00 00 00  48 11 c3`, false, false, 0)
	// mov rbx,[rsi]; mov rax,[0x9000], which is not there
	snippet(t, 0, `48 8b 1e  48 a1 00 90 00 00 00 00 00 00`, false, false, fault)
}

// A repeated string instruction with nothing to do, and CLD, with flags
// that are read after them.
func TestSnippetRepNothing(t *testing.T) {
	// xor ecx,ecx; cmp rax,rbx; cld; rep stosq; setc al; rep movsb; adc rdx,0
	snippet(t, 0, `31 c9  48 39 d8  fc  f3 48 ab  0f 92 c0  f3 a4  48 83 d2 00`, false, false, 0)
	// xor ecx,ecx; mov edi,0x9000; rep stosb: no access, so no fault
	snippet(t, 0, `31 c9  bf 00 90 00 00  f3 aa  48 ff c0`, false, false, 0)
}

// RDTSC and RDTSCP in the middle of a block: they change no flag, and the
// instructions after them run in the same go.
func TestSnippetClock(t *testing.T) {
	// cmp rax,rbx; mov rsi,[rsp+8]; rdtsc; setc bl; mov edi,eax; mov ecx,5;
	// push rdx; rdtscp; adc rax,[rsp+8]; add rdx,[rsp]; pop r8
	code, err := hex.DecodeString("4839d8488b7424080f310f92c389c7b905000000520f01f94813442408480314244158")
	if err != nil {
		t.Fatal(err)
	}
	for seed := range uint64(4) {
		var got [2]registers
		for k, native := range []bool{false, true} {
			c, _, r := snippetCPU(t, native, 0, code, false, seed)
			now := uint64(0x1_ffff_fff0)
			c.SetClock(func() uint64 { now += 0x7_0000_0009; return now })
			for range 2 {
				snippetRegisters(r, 0, seed)
				if ev := run(c, 1000); ev != gpf {
					t.Fatalf("event %d at %#x", ev, r.rip)
				}
			}
			if native && c.NativeInstructions != 2*11 {
				t.Errorf("%d instructions ran translated, not all", c.NativeInstructions)
			}
			got[k] = *r
			c.Close()
		}
		if got[0] != got[1] {
			t.Fatalf("seed %d: rip %#x flags %#x registers %x, the interpreter's are %#x %#x %x", seed,
				got[1].rip, got[1].flags, got[1].gpr, got[0].rip, got[0].flags, got[0].gpr)
		}
	}
}
