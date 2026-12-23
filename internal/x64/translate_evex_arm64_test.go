package x64

import (
	"bytes"
	"encoding/hex"
	"math/rand/v2"
	"strings"
	"testing"
)

// TestEVEXTranslated runs cases of the oracle (TestEVEXGolden's) on the
// interpreter and on the engine, all of them with the exceptions of
// floating point masked and denormals as they are, which translated code
// runs with, and compares what they leave. With the processor's alternate
// handling of floating point the exceptions raised are the same too
// (fpFlagsDiffer). ROOMETTE_EVEX_SEED and ROOMETTE_EVEX_COUNT choose the
// cases.
func TestEVEXTranslated(t *testing.T) {
	withV4(t)
	cases := evexCases(evexSeed(), evexCount())
	ci, mi, ri := newEVEXCPU()
	defer ci.Close()
	c, m, r := newEVEXCPU()
	defer c.Close()
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	problems := evexProblems{}
	for k := range cases {
		ec := &cases[k]
		ec.mxcsr = (ec.mxcsr | 0x1f80) &^ (mxcsrDAZ | mxcsrFTZ)
		want := evexRun(ci, mi, ri, ec)
		got := evexRun(c, m, r, ec)
		sameDeadFlags(want, got)
		if bytes.Equal(want, got) {
			continue
		}
		if fpFlagsDiffer() {
			g := append([]byte(nil), got...)
			le.PutUint32(g[16:], le.Uint32(g[16:])&^0x3f|le.Uint32(want[16:])&0x3f)
			if bytes.Equal(g, want) {
				continue
			}
		}
		problems.add(ec, want, got, "engine")
	}
	problems.report(t)
	t.Logf("%d cases, %d instructions translated", len(cases), c.NativeInstructions)
}

// evexSnippet runs code as snippet does, in a guest offered x86-64-v4,
// with all of each ZMM register and the opmask registers random, and
// reports the first difference between the interpreter and the engine.
func evexSnippet(t *testing.T, src string, event uint64) {
	t.Helper()
	withV4(t)
	code, err := hex.DecodeString(strings.Join(strings.Fields(src), ""))
	if err != nil {
		t.Fatal(err)
	}
	want := event
	if want == 0 {
		want = gpf
	}
	set := func(r *registers, seed uint64) {
		snippetRegisters(r, 0, seed)
		rng := rand.New(rand.NewPCG(seed, 3))
		for i := range r.zmm {
			for j := range r.zmm[i] {
				r.zmm[i][j] = byte(rng.Uint32())
			}
			if i%3 == 0 {
				// Numbers of ordinary size, of single or double precision.
				for j := 0; j < 64; j += 8 {
					le.PutUint64(r.zmm[i][j:], 0x3fe0000000000000+rng.Uint64()>>12|uint64(rng.IntN(2))<<63)
					if i%2 == 0 {
						le.PutUint64(r.zmm[i][j:], uint64(0x3f000000+rng.Uint32()>>9)<<32|uint64(0x40000000+rng.Uint32()>>9))
					}
				}
			}
		}
		for i := range r.k {
			r.k[i] = rng.Uint64() >> (rng.IntN(4) * 16)
		}
	}
	for seed := range uint64(6) {
		ci, mi, ri := snippetCPU(t, false, 0, code, false, seed)
		cn, mn, rn := snippetCPU(t, true, 0, code, false, seed)
		cn.eng.stats.Steps = map[string]uint64{}
		for round := range 2 {
			set(ri, seed)
			set(rn, seed)
			ei, en := run(ci, 100000), run(cn, 100000)
			if ei != want {
				t.Fatalf("seed %d round %d: the interpreter ended with event %d at %#x, not %d", seed, round, ei, ri.rip, want)
			}
			if en != ei {
				t.Fatalf("seed %d round %d: event %d at %#x, the interpreter's is %d at %#x", seed, round, en, rn.rip, ei, ri.rip)
			}
			maskExceptionFlags(ri, rn)
			if *ri != *rn {
				for g := range ri.gpr {
					if ri.gpr[g] != rn.gpr[g] {
						t.Errorf("register %d: %#x, the interpreter's is %#x", g, rn.gpr[g], ri.gpr[g])
					}
				}
				for x := range ri.zmm {
					if ri.zmm[x] != rn.zmm[x] {
						t.Errorf("zmm%d: %x, the interpreter's is %x", x, rn.zmm[x], ri.zmm[x])
					}
				}
				for k := range ri.k {
					if ri.k[k] != rn.k[k] {
						t.Errorf("k%d: %#x, the interpreter's is %#x", k, rn.k[k], ri.k[k])
					}
				}
				t.Fatalf("seed %d round %d: rip %#x flags %#x mxcsr %#x, the interpreter's are %#x %#x %#x",
					seed, round, rn.rip, rn.flags, rn.mxcsr, ri.rip, ri.flags, ri.mxcsr)
			}
			for p := range mi.page {
				for i := range mi.page[p] {
					if mi.page[p][i] != mn.page[p][i] {
						t.Fatalf("seed %d round %d: memory at %#x is %#x, the interpreter's is %#x", seed, round, p<<12|i, mn.page[p][i], mi.page[p][i])
					}
				}
			}
			if string(ci.ram[24:64]) != string(cn.ram[24:64]) {
				t.Fatalf("seed %d round %d: budget, count and event %x, the interpreter's are %x", seed, round, cn.ram[24:64], ci.ram[24:64])
			}
		}
		if cn.NativeInstructions == 0 {
			t.Fatal("nothing ran translated")
		}
		if seed == 0 {
			for name, n := range cn.eng.stats.Steps {
				t.Logf("interpreted %d times: %s", n, name)
			}
		}
		ci.Close()
		cn.Close()
	}
}

// The loop of glibc's strlen for EVEX, and the comparisons of its memchr:
// opmask registers that KORTEST, KMOV and the flags take from the
// comparisons right before them, and from the frame.
func TestEVEXSnippetStrlen(t *testing.T) {
	evexSnippet(t, `
		b9 04 00 00 00 62 e1 fd 28 6f 0a 62 e1 75 20 da 52 01 62 e1 fd 28 6f 5a 02 62 e1 65 20 da 62 03
		62 b2 6e 20 26 c2 62 b2 5e 20 26 d4 c4 e1 f9 98 d0 0f 94 c3 41 0f 92 c3 c5 fb 93 c0 48 81 c2 80 00
		00 00 ff c9 75 be c5 7b 93 ca 62 f1 7d 20 74 0e c5 7b 93 d1 45 09 ca`, 0)
}

// Comparisons into opmask registers of each size of element and vector,
// with an opmask and without, and the instructions of the opmask
// registers.
func TestEVEXSnippetOpmasks(t *testing.T) {
	evexSnippet(t, `
		44 0f b6 4a 05 62 c2 7d 28 7a c1 62 f1 7d 20 74 0a 62 f1 7d 20 74 5a 01 62 f3 65 28 25 e2 fe c5 fb
		93 c1 c5 fb 93 cb 62 f3 7d 21 3f 52 02 04 c4 61 fb 93 c2 62 e1 7f a9 6f 17 62 e1 7f 2b 7f 52 08 62
		a1 fd 00 ef c0 62 f3 55 48 3e 22 01 62 f3 4d 5c 1f 6a 10 02 62 f2 bd 48 27 f7 c5 f8 91 aa 00 02 00
		00 c5 f8 99 ee 0f 92 c3 0f 94 c7 c4 e1 d4 42 fc c5 ed 46 c9 c5 dd 4b d3 c4 e3 f9 33 df 0d c4 e1 f9
		44 e3 c5 ec 4a e9 c5 f9 90 36 c4 e1 f8 98 fe 41 0f 94 c4 41 0f 92 c5 62 d3 ad 48 3f c9 04 c5 7b 93
		f1 62 d3 9d 2d 1e d3 06 c5 79 93 fa 62 d1 0d 08 66 dd 62 f2 86 48 26 22 c4 e1 fb 93 c4 62 b3 fd 40
		1f e8 00 62 b3 6d 40 3f f1 07 62 b3 6d 40 1f f9 03 c4 e1 cd 45 c5 c4 e1 c4 47 c8 c5 ed 41 d9`, 0)
}

// Floating point of 128, 256 and 512 bits, with opmasks, zeroing and
// broadcasts, ZMM16 to ZMM31, and the moves of parts of vectors that dot
// products end with.
func TestEVEXSnippetFloat(t *testing.T) {
	evexSnippet(t, `
		62 f1 7c 48 28 02 62 e1 7c 48 10 8a 44 00 00 00 62 f1 7c 48 59 4a 02 62 f1 74 59 58 52 30 62 e2 6d
		ca a8 4a 04 62 e2 f5 40 b8 e1 62 e2 7d 58 98 2e 62 f2 7d 2e ba e9 c4 e2 f9 ac f1 62 f2 7d 48 96 f9
		62 72 fd cf b7 c1 62 a1 dd 43 5c f5 62 e1 74 48 5f f8 62 61 ed ac 5d c1 62 61 7c 48 51 c8 62 61 f5
		48 5e 52 05 62 e1 7c 48 29 4a 06 62 e1 fd 4d 11 b2 c4 01 00 00 62 62 7d 48 18 1f 62 63 7d 48 19 db
		02 62 e3 7d 48 1b cc 01 62 61 5e 08 58 e3 62 71 9f 00 59 4a 01 62 61 7c 48 c6 e9 1b 62 61 7c 48 15
		f1 62 63 6d 28 03 f9 05 62 71 6c 48 54 d1 62 71 ed 59 57 5a 08 62 63 7d 28 19 7a 24 01 62 63 fd 4a
		3b 6a 13 01`, 0)
}

// Integers: moves, widening, shifts and rotates by constants, VPTERNLOG,
// the moves of parts of vectors among them, broadcasts, and VMOVD and
// VMOVQ.
func TestEVEXSnippetIntegers(t *testing.T) {
	evexSnippet(t, `
		62 f1 7d 48 6f 22 62 f1 7d 48 6f 6a 01 62 f3 5d 48 1f 4a 02 06 62 f1 5d 49 fa c5 62 f2 7d 48 35 d0
		62 f3 7d 48 3b c3 01 62 e2 7d 48 20 d3 62 e2 7d c9 32 dc c4 e2 7d 23 4a 10 62 f1 e5 48 d4 d2 62 f1
		5d 40 72 f5 03 62 f1 d5 42 72 62 03 3f 62 f1 4d 40 72 cc 07 62 f1 c5 40 72 c5 0d 62 f1 3d 40 71 d5
		11 62 f1 75 58 72 22 28 62 62 7d 48 1c cc 62 72 fd 2b 1f cd 62 62 d5 48 3b d4 62 62 dd db 3d 5a 20
		62 63 d5 48 25 e4 96 62 63 55 5c 25 2a ca 62 f3 55 28 25 f4 01 62 f3 d5 08 25 fc d8 62 63 55 48 43
		f4 4e 62 63 d5 28 43 fc 01 62 e3 dd 48 3a c3 01 62 e3 7d 40 38 4a 04 02 62 a3 75 46 3a c0 00 62 f3
		d5 48 03 f4 03 62 f3 55 48 03 fc 04 62 f3 55 48 03 ef 09 62 72 fd 48 7c c0 62 72 7d 49 58 cc 62 72
		7d 48 5a 12 62 72 fd 48 5b 5a 01 62 71 d5 cd df e4 62 71 55 4e fc ec 62 72 55 48 00 f4 62 e1 7d 08
		7e e0 62 c1 fd 08 7e e9 62 e1 fd 08 6e f1 62 e1 7d 08 6e 3a 62 61 fd 08 7e 42 09 62 11 fe 08 7e f9
		62 f2 d5 48 37 fc c4 61 fb 93 d7 62 f1 ff 4f 6f e5 62 f1 7f ce 6f e6 62 f1 fd 49 7f 62 0c 62 f1 55
		48 d5 dc 62 f2 55 2a 40 dc`, 0)
}

// Loads and stores with opmasks beside a page that may only be read and
// one that is not there: what the opmask leaves out does not fault, and a
// store of the whole vector does.
func TestEVEXSnippetMaskedMemory(t *testing.T) {
	evexSnippet(t, `
		62 f1 7f c9 6f 8a e0 0f 00 00 62 f1 7e 4a 7f 4a 3f 62 f1 fe 48 6f 52 7f 62 f1 fe 28 6f 9a e0 1f 00
		00 c4 e1 e4 47 db 62 f1 7f 4b 7f 52 40 c5 f9 92 e0 62 f1 ff 4c 6f a2 f0 2f 00 00 62 f1 5d 4b fe b2
		e0 2f 00 00 48 c7 c0 ff ff 00 00 c4 e1 fb 92 e8 62 f1 7f 4d 6f aa e0 2f 00 00 62 f1 7f 4d 7f aa f0
		0f 00 00 62 f1 fe 48 7f 52 40`, fault)
	// A load whose opmask selects an element in the page that is not
	// there.
	evexSnippet(t, `
		62 f1 ff 49 6f ba f0 0f 00 00 62 f1 45 48 74 52 01 c4 e1 fb 93 ca b8 00 01 00 00 c5 fb 92 e0 62 f1
		ff 4c 6f a2 f0 2f 00 00`, fault)
}

// Moves that have to be aligned among the accesses of a group (lookup):
// one that is, and one that is not, which faults with the flags that the
// comparison before it left.
func TestEVEXSnippetAlignedInGroup(t *testing.T) {
	evexSnippet(t, `48 39 c8  62 f1 fe 48 6f 0a  62 f1 fd 48 6f 5a 01  62 f1 fd 48 6f 92 20 00 00 00`, gpf)
}

// Permutes by vectors of indexes, with one table and two, and by a
// constant; conversions between integers and floating point; comparisons
// of floating point into opmask registers; blends by an opmask; and the
// moves between opmask registers and vectors.
func TestEVEXSnippetPermutes(t *testing.T) {
	evexSnippet(t, `
		62 e2 65 48 7e d5 62 b2 65 49 7e ea 62 f2 dd ca 76 72 01 62 e2 45 38 7f 1a 62 52 b5 08 75 d0 62 c2
		9d 48 7d e3 62 c2 0d 48 36 ed 62 e2 05 2b 16 72 04 62 a3 fd 48 00 f8 1b 62 63 fd 38 01 02 4e 62 22
		ed 44 36 c9 62 22 dd 20 8d d3 62 f1 7c 48 5b e4 62 61 7f ad 7a 5a 02 62 61 fe 48 e6 e1 62 61 7e 4e
		5b e8 62 61 7d 28 5b f2 62 61 fd 48 7a fb 62 f1 6c 48 c2 c8 01 c5 f8 93 c1 62 f1 e5 49 c2 52 01 04
		c5 f9 93 ca 62 f1 4c 28 c2 d8 03 62 f1 4c 5b c2 22 06 62 f2 55 49 64 f4 62 f2 55 ca 66 7a 01 62 72
		d5 48 65 c4 62 72 7e 48 28 c9 62 72 7e 28 38 d2 62 d2 7e 48 29 eb c4 61 fb 93 c5 62 d2 fe 48 39 f4
		62 d2 fe 08 29 fd`, 0)
}

// Narrowing moves into registers and memory, of each size and saturation,
// with opmasks and without; and shifts and rotates by the counts in a
// vector, of all the bits and fewer.
func TestEVEXSnippetNarrowAndShift(t *testing.T) {
	evexSnippet(t, `
		62 f2 7e 48 35 ca 62 b2 7e 49 25 dc 62 f2 7e ca 15 e5 62 f2 7e 48 32 f7 62 52 7e 48 22 c1 62 52 7e
		48 14 d3 62 52 7e 4b 31 e5 62 52 7e 4c 23 f7 62 a2 7e cd 10 c1 62 a2 7e 28 30 d3 62 a2 7e 08 21 ee
		62 b2 7e 49 32 f7 62 f2 7e 48 35 0a 62 f2 7e 49 31 5a 04 62 f2 7e 28 34 62 0c 62 f2 7e 08 32 6a 38
		62 f2 7e 4e 20 72 04 62 f1 8d 40 73 d1 3a 62 f1 95 40 73 d4 39 62 f1 1d 40 72 d7 1b 62 d1 25 40 71
		d2 0c 62 d1 2d 40 71 d5 0b 62 b1 35 40 72 d0 1a 62 92 6d 48 47 dc 62 92 d5 49 45 f6 62 12 bd ca 11
		cb 62 12 ad 48 46 dd 62 72 ad 48 46 22 62 72 9d 58 47 6a 01 62 82 85 28 10 c2 62 82 ed 00 12 db 62
		82 55 40 46 f1 62 82 55 40 45 f9 62 02 f5 48 47 c5 62 02 3d 40 15 cc 62 02 a5 43 14 e5 62 f2 ed 48
		15 42 01 62 92 6d 08 14 d9 62 92 dd 48 15 ee 62 72 3d cc 14 f7`, 0)
}
