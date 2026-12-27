//go:build arm64 || amd64

package a64

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/arch/arm64/arm64asm"
)

// fpExtensionSpace lists instruction words of the encoding groups that the
// floating-point extensions are in: every value of the fields that are not
// registers (some of the fixed-point scales and constants), with Rd 0,
// Rn 1, Rm 2 and Ra 3. It has words of every kind: those of the
// extensions, those that x/arch decodes and unallocated ones.
func fpExtensionSpace() []uint32 {
	var words []uint32
	// each adds base with every combination of the values of the fields
	// given as (shift, width).
	each := func(base uint32, fields ...[2]uint32) {
		n := uint32(1)
		for _, f := range fields {
			n <<= f[1]
		}
		for v := range n {
			w := base
			for _, f := range fields {
				w |= (v & (1<<f[1] - 1)) << f[0]
				v >>= f[1]
			}
			words = append(words, w)
		}
	}
	const rn, rm, ra = 1 << 5, 2 << 16, 3 << 10
	q, u, size := [2]uint32{30, 1}, [2]uint32{29, 1}, [2]uint32{22, 2}
	// Scalar floating point.
	each(0x1e204000|rn, size, [2]uint32{15, 6})                     // one source
	each(0x1e202000|rm|rn, size, [2]uint32{14, 2}, [2]uint32{0, 5}) // compare
	each(0x1e201000, size, [2]uint32{13, 8}, [2]uint32{5, 1})       // constants, and imm5
	each(0x1e200400|rm|rn|0b0110, size, [2]uint32{12, 4}, [2]uint32{4, 1})
	each(0x1e200800|rm|rn, size, [2]uint32{12, 4})
	each(0x1e200c00|rm|rn, size, [2]uint32{12, 4})
	each(0x1f000000|rm|ra|rn, size, [2]uint32{21, 1}, [2]uint32{15, 1})
	each(0x1e200000|rn, [2]uint32{31, 1}, size, [2]uint32{16, 5}) // and integer
	for _, scale := range []uint32{0, 1, 31, 32, 33, 48, 63} {
		each(0x1e000000|scale<<10|rn, [2]uint32{31, 1}, size, [2]uint32{16, 5}) // and fixed point
	}
	// Some general registers that live in memory on an AArch64 host.
	words = append(words, 0x1ef8002b, 0x9ef9002b, 0x1ee2018c, 0x9ee3018c, 0x1ee6002c, 0x9ee7018c, 0x1e7e002d)

	// AdvSIMD.
	each(0x0e200400|rm|rn, q, u, size, [2]uint32{11, 5})                                  // three of one kind
	each(0x0e000400|rm|rn, q, u, [2]uint32{23, 1}, [2]uint32{11, 3})                      // three of one kind, half precision
	each(0x0e008400|rm|rn, q, u, size, [2]uint32{11, 4})                                  // three, extension
	each(0x5e000400|rm|rn, u, size, [2]uint32{21, 1}, [2]uint32{11, 5})                   // scalar three of one kind
	each(0x0e200800|rn, q, u, size, [2]uint32{12, 5}, [2]uint32{17, 2}, [2]uint32{19, 2}) // two, and half precision
	each(0x5e200800|rn, u, size, [2]uint32{12, 5}, [2]uint32{17, 2}, [2]uint32{19, 2})    // scalar two
	each(0x0e300800|rn, q, u, size, [2]uint32{12, 5})                                     // across the elements
	each(0x5e300800|rn, u, size, [2]uint32{12, 5})                                        // scalar pairs
	each(0x0f000000|2<<16|rn, q, u, size, [2]uint32{12, 4}, [2]uint32{20, 2}, [2]uint32{11, 1})
	each(0x5f000000|2<<16|rn, u, size, [2]uint32{12, 4}, [2]uint32{20, 2}, [2]uint32{11, 1})
	for _, imm8 := range []uint32{0, 0x70, 0x7f, 0x80, 0x1f, 0xe0, 0x55} {
		each(0x0f000400|imm8>>5<<16|imm8&31<<5, q, u, [2]uint32{11, 5}) // modified immediate
	}
	for _, shift := range []uint32{0x10, 0x11, 0x17, 0x1f, 0x20, 0x3f, 0x40} {
		each(0x0f000400|shift<<16|rn, q, u, [2]uint32{11, 5}) // shift by an immediate
		each(0x5f000400|shift<<16|rn, u, [2]uint32{11, 5})
	}
	slices.Sort(words)
	return slices.Compact(words)
}

// fpForms is fpExtensionForms and the instructions of floating point that
// x/arch decodes in fpExtensionSpace, which FEAT_AFP changes too.
func fpForms() []uint32 {
	forms := fpExtensionForms()
	for _, w := range fpExtensionSpace() {
		if in, err := decodeInstruction(w); err == nil {
			if op := in.Op.String(); strings.HasPrefix(op, "F") || strings.HasSuffix(op, "CVTF") {
				forms = append(forms, w)
			}
		}
	}
	slices.Sort(forms)
	return slices.Compact(forms)
}

// fpExtensionForms is the part of fpExtensionSpace that decodeExtension
// decodes and x/arch does not, with every constant of FMOV.
func fpExtensionForms() []uint32 {
	var forms []uint32
	for _, w := range fpExtensionSpace() {
		if _, err := decodeInstruction(w); err == nil || decodeExtension(w).name == "" {
			continue
		}
		forms = append(forms, w)
	}
	for imm8 := range uint32(256) {
		forms = append(forms, 0x1ee01000|imm8<<13, 0x4f00fc00|imm8>>5<<16|imm8&31<<5)
	}
	slices.Sort(forms)
	return slices.Compact(forms)
}

// TestFPExtensionDecode checks a sample of encodings, written down from an
// assembler, and that x/arch decodes none of the extensions.
func TestFPExtensionDecode(t *testing.T) {
	for w, want := range map[uint32]string{
		0x1ee22820: "FADD h0, h1, h2", 0x1ee1c020: "FSQRT h0, h1", 0x0e421420: "FADD v0.4h, v1.4h, v2.4h",
		0x1ee60020: "FMOV w0, h1", 0x9ee70020: "FMOV h0, x1", 0x1ef80020: "FCVTZS w0, h1",
		0x1ec2fc20: "SCVTF h0, w1, #1", 0x5e421c20: "FMULX h0, h1, h2", 0x0e22ec20: "FMLAL v0.2s, v1.2h, v2.2h",
		0x6e82cc20: "FCMLA v0.4s, v1.4s, v2.4s, #1", 0x6e42fc20: "BFDOT v0.4s, v1.8h, v2.8h",
		0x1e7e0020: "FJCVTZS w0, d1", 0x1e284020: "FRINT32Z s0, s1", 0x1e634020: "BFCVT h0, s1",
		0x4ea16820: "BFCVTN2 v0.8h, v1.4s", 0x6e42ec20: "BFMMLA v0.4s, v1.8h, v2.8h",
		0x2e42e420: "FCADD v0.4h, v1.4h, v2.4h, #0", 0x0f00fc00: "FMOV v0.4h, #0x4000", 0x0e30c820: "FMAXNMV h0, v1.4h",
		0x5e30d820: "FADDP h0, v1.2h", 0x6fb28820: "FMLAL2 v0.4s, v1.4h, v2.h[7]",
		0x4ff2f820: "BFMLALT v0.4s, v1.8h, v2.h[7]", 0x0f321020: "FMLA v0.4h, v1.4h, v2.h[3]",
		0x0e79d820: "SCVTF v0.4h, v1.4h", 0x6f627820: "FCMLA v0.8h, v1.8h, v2.h[3], #3",
		0x0f62f820: "BFDOT v0.2s, v1.4h, v2.s[3]", 0x6e61f820: "FRINT64X v0.2d, v1.2d",
		0x6f10fc20: "FCVTZU v0.8h, v1.8h, #16", 0x7f329820: "FMULX h0, h1, v2.h[7]",
	} {
		if got := fpExtensionText(decodeExtension(w)); got != want {
			t.Errorf("%#08x: %q, want %q", w, got, want)
		}
	}
	for _, w := range fpExtensionForms() {
		if in, err := decodeInstruction(w); err == nil {
			t.Errorf("%#08x: x/arch decodes %v", w, in)
		}
	}
}

// fpExtensionText writes a decoded instruction as an assembler would,
// near enough to compare.
func fpExtensionText(v vectorOp) string {
	var args []string
	for _, a := range v.args {
		shape := func() string {
			return strconv.Itoa(a.count) + strings.ToLower(string("?bh?s???d"[a.size]))
		}
		switch a.kind {
		case 'x':
			args = append(args, fmt.Sprintf("%c%d", "????w???x"[a.size], a.reg))
		case 'v':
			if a.count == 1 {
				args = append(args, fmt.Sprintf("%c%d", "?bh?s???dq"[a.size], a.reg))
			} else {
				args = append(args, fmt.Sprintf("v%d.%s", a.reg, shape()))
			}
		case 'l':
			args = append(args, fmt.Sprintf("v%d.%c[%d]", a.reg, "?bh?s???d"[a.size], a.index))
		case 'i':
			if a.imm <= 64 {
				args = append(args, fmt.Sprintf("#%d", a.imm))
			} else {
				args = append(args, fmt.Sprintf("#%#x", a.imm))
			}
		}
	}
	return v.name + " " + strings.Join(args, ", ")
}

// fpCaseCount is how many inputs each form of TestFPExtensions runs with.
func fpCaseCount() int {
	if n, err := strconv.Atoi(os.Getenv("ROOMETTE_FPEXT_CASES")); err == nil && n > 0 {
		return n
	}
	return 48
}

// Values at the edges of each format: zeros, infinities, NaNs of both
// kinds, denormal numbers, the ends of the normal range, ties, and the
// limits of the integers that conversions give.
var fpEdges = map[int][]uint64{
	2: {0, 0x8000, 0x7c00, 0xfc00, 0x7e00, 0xfe00, 0x7e01, 0x7c01, 0xfd55, 0x0001, 0x8001, 0x03ff, 0x83ff, 0x0400,
		0x8400, 0x7bff, 0xfbff, 0x3c00, 0xbc00, 0x3800, 0x3e00, 0x4000, 0x4200, 0x3c01, 0x3bff, 0x4100, 0xc100,
		0x4300, 0x3a00, 0x7800, 0xf800, 0x77ff, 0x0200, 0x6bff, 0x7a00, 0x5bff, 0x5c00, 0x3555, 0x0401, 0x3401},
	4: {0, 0x80000000, 0x7f800000, 0xff800000, 0x7fc00000, 0xffc00001, 0x7f800001, 0xff812345, 0x00000001,
		0x807fffff, 0x007fffff, 0x00800000, 0x80800000, 0x7f7fffff, 0xff7fffff, 0x3f800000, 0xbf800000,
		0x3f000000, 0x3fc00000, 0x40200000, 0xc0200000, 0x4f000000, 0x4effffff, 0xcf000000, 0xcf000001,
		0x4f800000, 0x5f000000, 0x5effffff, 0xdf000000, 0xdf000001, 0x5f800000, 0x477fe000, 0x477ff000,
		0x477fefff, 0x38800000, 0x33800000, 0x33000000, 0x33000001, 0x387fc000, 0x387fe000, 0x3f808000,
		0x3f818000, 0x3f80c000, 0x3f807fff, 0x7f7f8000, 0x7f7f7fff, 0x00808000, 0x00ff8000, 0x3f7fffff},
	8: {0, 1 << 63, 0x7ff0000000000000, 0xfff0000000000000, 0x7ff8000000000000, 0xfff8000000000001,
		0x7ff0000000000001, 0xfff0000000012345, 1, 0x800fffffffffffff, 0x000fffffffffffff, 0x0010000000000000,
		0x7fefffffffffffff, 0xffefffffffffffff, 0x3ff0000000000000, 0xbff0000000000000, 0x3fe0000000000000,
		0x3ff8000000000000, 0x4004000000000000, 0xc004000000000000, 0x41dfffffffc00000, 0x41dfffffffe00000,
		0x41e0000000000000, 0xc1e0000000000000, 0xc1e0000000100000, 0xc1e0000000200000, 0x41efffffffe00000,
		0x41f0000000000000, 0x41f0000000100000, 0x43e0000000000000, 0x43dfffffffffffff, 0xc3e0000000000000,
		0xc3e0000000000001, 0x43f0000000000000, 0x4540000000000000, 0xc54000000000000f, 0x3e70000000000000,
		0x380fffffffffffff, 0x47efffffe0000000, 0x47efffff00000000, 0x36a0000000000000, 0x3fefffffffffffff},
}

// fpValue is a value of a lane of size bytes of the given kind: a float
// ('f'), a BFloat16 number ('b') or an integer ('i'). Half of them are at
// an edge; the others are random, most of them near one.
func fpValue(r *rand.Rand, size int, kind byte) uint64 {
	bits := uint(8 * size)
	switch {
	case kind == 'i':
		if r.IntN(2) == 0 { // a power of two, one more or one less, either sign
			v := uint64(1)<<r.IntN(int(bits)) + uint64(r.IntN(3)) - 1
			if r.IntN(2) == 0 {
				v = -v
			}
			return v & mask(uint32(bits))
		}
		return r.Uint64() & mask(uint32(bits))
	case kind == 'b':
		if r.IntN(2) == 0 {
			edges := fpEdges[4]
			return edges[r.IntN(len(edges))] >> 16
		}
		return fpValue(r, 4, 'f') >> 16
	case r.IntN(2) == 0:
		edges := fpEdges[size]
		return edges[r.IntN(len(edges))] ^ uint64(r.IntN(2))<<(bits-1)
	case r.IntN(3) == 0:
		return r.Uint64() & mask(uint32(bits))
	}
	// A number between 2^-8 and 2^8 or so, of either sign.
	f := format(size)
	exp := uint64(f.bias + r.IntN(17) - 8)
	return uint64(r.IntN(2))*f.sign | exp<<f.frac | r.Uint64()&mask(f.frac)
}

// decodeVector decodes an instruction of floating point or AdvSIMD as
// x/arch does, or as decodeExtension does where x/arch decodes nothing: its
// mnemonic and its operands, of which fpInputs looks at the V registers and
// the size of their elements.
func decodeVector(i uint32) vectorOp {
	inst, err := decodeInstruction(i)
	if err != nil {
		return decodeExtension(i)
	}
	v := vectorOp{word: i, name: inst.Op.String()}
	for k, arg := range inst.Args {
		if arg == nil {
			break
		}
		v.args[k] = argOperand(arg)
	}
	return v
}

// argOperand is an operand of x/arch: a register, with the size of its
// elements, or else an immediate, whose value the tests do not need.
func argOperand(arg arm64asm.Arg) operand {
	switch a := arg.(type) {
	case arm64asm.Reg:
		// x/arch numbers W0 to WZR, X0 to XZR, then B, H, S, D and Q0 to 31.
		switch {
		case a <= arm64asm.WZR:
			return operand{kind: 'x', reg: uint32(a-arm64asm.W0) & 31, size: 4, count: 1}
		case a <= arm64asm.XZR:
			return operand{kind: 'x', reg: uint32(a-arm64asm.X0) & 31, size: 8, count: 1}
		}
		for k, first := range []arm64asm.Reg{arm64asm.B0, arm64asm.H0, arm64asm.S0, arm64asm.D0, arm64asm.Q0} {
			if a >= first && a < first+32 {
				return operand{kind: 'v', reg: uint32(a - first), size: 1 << k, count: 1}
			}
		}
	case arm64asm.RegisterWithArrangement, arm64asm.RegisterWithArrangementAndIndex:
		// V<n>.<count><size>, or V<n>.<size>[<index>], perhaps in a list.
		text := strings.TrimPrefix(arg.String(), "{")
		reg, shape, _ := strings.Cut(text, ".")
		n, _ := strconv.Atoi(reg[1:])
		o := operand{kind: 'v', reg: uint32(n), count: 1}
		digits := len(shape) - len(strings.TrimLeft(shape, "0123456789"))
		if digits != 0 {
			o.count, _ = strconv.Atoi(shape[:digits])
		}
		o.size = 1 << strings.IndexByte("BHSDQ", shape[digits])
		if _, lane, ok := strings.Cut(shape, "["); ok {
			o.kind = 'l'
			o.index, _ = strconv.Atoi(strings.TrimSuffix(lane, "]"))
		}
		return o
	}
	return operand{kind: 'i', count: 1}
}

// fpInputs says what kind of value each register of a form holds.
func fpInputs(v vectorOp) (kinds map[uint32][2]int) {
	kinds = map[uint32][2]int{}
	for k, a := range v.args {
		if a.kind != 'v' && a.kind != 'l' {
			continue
		}
		kind := 'f'
		switch {
		case strings.HasPrefix(v.name, "BF") && v.name != "BFCVT" && v.name != "BFCVTN" && v.name != "BFCVTN2" && k > 0:
			kind = 'b'
			a.size = 2
		case (v.name == "SCVTF" || v.name == "UCVTF") && k == 1:
			kind = 'i'
		}
		kinds[a.reg] = [2]int{a.size, int(kind)}
	}
	return
}

// fpState is the part of the register frame that the forms read or write.
func fpState(ram []byte) []byte {
	return slices.Clone(ram[testRegs:][:RegV+32*16])
}

// TestFPExtensions runs every form of floating point (fpForms) on the
// interpreter and on the translator, with random and edge inputs, in every
// rounding mode, with FZ, FZ16, DN, AHP and FEAT_AFP's FIZ, AH and NEP set
// or clear, and compares the two register frames. On an AArch64 host with the extensions the
// translator copies each of them, so that the processor itself is the
// reference. The results also make a hash for each form, which has to be
// the one in testdata/fpext.golden, as an Apple M4 made it: on other
// hosts that compares the interpreter with that processor.
func TestFPExtensions(t *testing.T) {
	if testing.Short() {
		t.Skip("long")
	}
	cases := fpCaseCount()
	m := newMachine(t)
	m.e.SetPGD(testPGD)
	ref := NewInterpreter(m.ram, nil)
	mixed := NewInterpreter(m.ram, m.e)
	native := hostCopiesFPExtensions()
	c := m.ram[testCPU:]
	goldenCases, golden := readFPGolden(t)
	var record strings.Builder
	forms := fpForms()
	total, fallbacks, failed, changed := 0, 0, 0, 0
	byName := map[string]int{}
	only := os.Getenv("ROOMETTE_FPEXT_ONLY") // a mnemonic, to look at its forms alone
	for fi, w := range forms {
		v := decodeVector(w)
		if only != "" && v.name != only {
			continue
		}
		kinds := fpInputs(v)
		m.code(codeVA, w, svc)
		m.e.reset()
		r := rand.New(rand.NewPCG(uint64(w), uint64(fi)))
		hash := sha256.New()
		for k := range cases {
			// The inputs.
			regs := m.ram[testRegs:]
			for g := range 31 {
				le.PutUint64(regs[8*g:], fpValue(r, 8, 'i'))
			}
			for reg := range uint32(32) {
				kind, ok := kinds[reg]
				for b := 0; b < 16; b += 8 {
					le.PutUint64(regs[RegV+16*int(reg)+b:], r.Uint64())
				}
				if !ok {
					continue
				}
				for lane := 0; lane < 16; lane += kind[0] {
					var b [8]byte
					le.PutUint64(b[:], fpValue(r, kind[0], byte(kind[1])))
					copy(regs[RegV+16*int(reg)+lane:][:kind[0]], b[:])
				}
			}
			// RMode, FZ, DN, AHP, FZ16 and FEAT_AFP's FIZ, AH and NEP.
			fpcr := uint32(r.IntN(4))<<22 | uint32(r.IntN(8))<<24 | uint32(r.IntN(2))<<19 | uint32(r.IntN(8))
			if r.IntN(4) == 0 {
				fpcr = 0
			}
			fpsr := uint32(0)
			if r.IntN(8) == 0 {
				fpsr = r.Uint32() & 0x0800009f
			}
			le.PutUint32(regs[RegNZCV:], r.Uint32()&0xf0000000)
			le.PutUint32(regs[RegFPCR:], fpcr)
			le.PutUint32(regs[RegFPSR:], fpsr)
			le.PutUint64(regs[RegPC:], codeVA)
			before := fpState(m.ram)

			// The interpreter alone.
			le.PutUint64(c[CPUBudget:], 2)
			if ev := ref.Run(testCPU, testRegs, 2); ev != EvSyscall {
				t.Fatalf("%#08x %s: interpreter event %d", w, v.name, ev)
			}
			want := fpState(m.ram)

			// The translator, and the interpreter where it leaves an
			// instruction to it.
			copy(m.ram[testRegs:], before)
			le.PutUint64(c[CPUBudget:], 2)
			for {
				steps, event := m.e.Run(testCPU, testRegs, false)
				if event == EvSyscall {
					break
				}
				if event >= 0 {
					t.Fatalf("%#08x %s: event %d", w, v.name, event)
				}
				if !fallbackExpected(w, fpcr) {
					fallbacks++
				}
				if ev := mixed.Run(testCPU, testRegs, steps); ev == EvSyscall {
					break
				}
			}
			got := fpState(m.ram)
			total++
			if !bytes.Equal(got[:RegPC], before[:RegPC]) || !bytes.Equal(got[RegNZCV:], before[RegNZCV:]) {
				changed++
			}
			hash.Write(before)
			hash.Write(got)
			if !bytes.Equal(got, want) {
				failed++
				byName[fmt.Sprintf("%08x %s", w, v.name)]++
				if byName[fmt.Sprintf("%08x %s", w, v.name)] <= 2 && failed <= 60 {
					t.Errorf("%#08x %s, case %d, FPCR %#x:\n%s", w, v.name, k, fpcr, fpDiff(before, want, got))
				}
			}
		}
		sum := fmt.Sprintf("%x", hash.Sum(nil)[:12])
		fmt.Fprintf(&record, "%08x %s %s\n", w, v.name, sum)
		if g, ok := golden[w]; ok && cases == goldenCases && g != sum {
			failed++
			if failed <= 40 {
				t.Errorf("%#08x %s: results differ from the hardware's (testdata/fpext.golden)", w, v.name)
			}
		}
	}
	if out := os.Getenv("ROOMETTE_FPEXT_RECORD"); out != "" && native {
		os.WriteFile(out, []byte(fmt.Sprintf("cases %d\n%s", cases, record.String())), 0o644)
	}
	if native && fallbacks != 0 {
		t.Errorf("%d instructions were left to the interpreter", fallbacks)
	}
	if len(byName) != 0 {
		t.Errorf("differences: %v", byName)
	}
	t.Logf("%d forms, %d cases (%d with a result), native %v, %d to the interpreter, %d golden", len(forms), total, changed, native, fallbacks, len(golden))
}

// hostCopiesFPExtensions says whether the translator copies every form
// onto this processor.
func hostCopiesFPExtensions() bool {
	for _, w := range fpForms() {
		if !translatesFPExtension(w) {
			return false
		}
	}
	return hostRunsFPCR(FpcrFIZ | FpcrAH | FpcrNEP)
}

// readFPGolden reads the hashes that the forms had on an Apple M4, and the
// number of cases they are of: testdata/fpext.golden, or the file that
// ROOMETTE_FPEXT_GOLDEN names.
func readFPGolden(t *testing.T) (cases int, hashes map[uint32]string) {
	name := os.Getenv("ROOMETTE_FPEXT_GOLDEN")
	if name == "" {
		name = filepath.Join("testdata", "fpext.golden")
	}
	f, err := os.Open(name)
	if err != nil {
		t.Logf("no hashes: %v", err)
		return 0, nil
	}
	defer f.Close()
	hashes = map[uint32]string{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		switch {
		case len(fields) == 2 && fields[0] == "cases":
			cases, _ = strconv.Atoi(fields[1])
		case len(fields) == 3:
			if w, err := strconv.ParseUint(fields[0], 16, 32); err == nil {
				hashes[uint32(w)] = fields[2]
			}
		}
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return cases, hashes
}

// fpDiff shows the inputs and where two results differ.
func fpDiff(before, want, got []byte) string {
	var b strings.Builder
	row := func(name string, at, n int) {
		if !bytes.Equal(want[at:at+n], got[at:at+n]) {
			fmt.Fprintf(&b, "  %-5s in %x\n        interpreter %x\n        translator  %x\n", name, before[at:at+n], want[at:at+n], got[at:at+n])
		}
	}
	for g := range 31 {
		row(fmt.Sprintf("x%d", g), 8*g, 8)
	}
	row("nzcv", RegNZCV, 4)
	row("fpsr", RegFPSR, 4)
	row("fpcr", RegFPCR, 4)
	for i := range 32 {
		row(fmt.Sprintf("v%d", i), RegV+16*i, 16)
	}
	fmt.Fprintf(&b, "  v0 %x v1 %x v2 %x v3 %x\n", before[RegV:][:16], before[RegV+16:][:16], before[RegV+32:][:16], before[RegV+48:][:16])
	return b.String()
}

// TestFPExtensionLLVM compares decodeExtension with LLVM's disassembler,
// for the words of fpExtensionSpace with random registers, where x/arch
// decodes nothing: the same words are allocated, with the same mnemonic and
// registers. It runs where ROOMETTE_LLVM names a directory with clang and
// llvm-objdump.
func TestFPExtensionLLVM(t *testing.T) {
	dir := os.Getenv("ROOMETTE_LLVM")
	if dir == "" {
		t.Skip("ROOMETTE_LLVM is not set")
	}
	r := rand.New(rand.NewPCG(1, 2))
	var words []uint32
	decodes := func(w uint32) bool { _, err := decodeInstruction(w); return err == nil }
	for _, w := range fpExtensionSpace() {
		if decodes(w) {
			continue
		}
		words = append(words, w)
		for range 3 {
			if w2 := w&^0x3ff | r.Uint32()&0x3ff; !decodes(w2) { // other Rd and Rn
				words = append(words, w2)
			}
		}
	}
	tmp := t.TempDir()
	var src strings.Builder
	for _, w := range words {
		fmt.Fprintf(&src, ".inst %#08x\n", w)
	}
	asm, obj := filepath.Join(tmp, "w.s"), filepath.Join(tmp, "w.o")
	os.WriteFile(asm, []byte(src.String()), 0o644)
	if out, err := exec.Command(filepath.Join(dir, "clang"), "-c", "-target", "aarch64-linux-gnu", asm, "-o", obj).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	out, err := exec.Command(filepath.Join(dir, "llvm-objdump"), "-d", "--no-show-raw-insn",
		"--mattr=+fullfp16,+fp16fml,+bf16,+complxnum,+jsconv,+fptoint", obj).Output()
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	at := regexp.MustCompile(`^\s*[0-9a-f]+:\s+(.*)$`)
	for _, line := range strings.Split(string(out), "\n") {
		if m := at.FindStringSubmatch(line); m != nil {
			lines = append(lines, strings.ReplaceAll(m[1], "\t", " "))
		}
	}
	if len(lines) != len(words) {
		t.Fatalf("%d lines for %d words", len(lines), len(words))
	}
	register := regexp.MustCompile(`^(v[0-9]+\.|[wxbhsdq][0-9]+$)`)
	registers := func(text string) string {
		fields := strings.FieldsFunc(text, func(c rune) bool { return c == ' ' || c == ',' })
		regs := fields[:1] // and the mnemonic
		for _, f := range fields[1:] {
			if register.MatchString(f) {
				regs = append(regs, f)
			}
		}
		return strings.Join(regs, " ")
	}
	mismatches := 0
	for i, w := range words {
		mine := decodeExtension(w)
		theirs := lines[i]
		allocated := !strings.HasPrefix(theirs, "<unknown>") && !strings.HasPrefix(theirs, ".")
		// FCMP with zero has Rm zero, which is the only form that
		// x/arch decodes for the other sizes.
		sbz := w&0xffe0fc0f == 0x1ee02008 && w>>16&31 != 0
		ok := allocated == (mine.name != "") || sbz
		if ok && allocated && !sbz {
			text := strings.ToLower(fpExtensionText(mine))
			if mine.name == "BFDOT" {
				text = strings.ReplaceAll(text, ".s[", ".2h[")
			}
			text = strings.NewReplacer("w31", "wzr", "x31", "xzr").Replace(text)
			ok = registers(text) == registers(theirs)
		}
		if !ok {
			mismatches++
			if mismatches < 50 {
				t.Errorf("%#08x: llvm %q, decodeExtension %q", w, theirs, fpExtensionText(mine))
			}
		}
	}
	t.Logf("%d words, %d differ", len(words), mismatches)
}
