//go:build amd64 || arm64

package x64

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand/v2"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	x "golang.org/x/arch/x86/x86asm"
)

// The floating point of AVX, FMA and F16C against a processor. fpCases
// makes instructions of each form on registers: the destination is XMM0 or
// YMM0, VEX.vvvv names 1, ModRM.rm 2 and a register in the constant 3, a
// general register is RAX; their numbers are special ones, of either
// width, and MXCSR rounds every way, with denormals taken for zeros and
// flushed or not, and exceptions masked or not.
//
// ROOMETTE_FP_CASES=file writes them (TestFPCases), testdata/fpprobe.c runs
// them on the processor, and with ROOMETTE_FP_RESULTS=its output
// TestFPOracle runs them on the interpreter and compares.

const (
	fpCaseSize   = 160
	fpResultSize = 152
)

type fpCase struct {
	code  []byte
	ymm   [4][32]byte
	rax   uint64
	mxcsr uint32
}

// fpForms is the forms of floating point that the oracle has cases of:
// all but those of memory only, and the approximations of RCP and RSQRT,
// which processors make each their own way.
func fpForms() (cases []vexCase) {
	fp := map[x.Op]bool{}
	for op, f := range VEXSSE {
		switch f.Op {
		case x.ADDPS, x.ADDPD, x.SUBPS, x.SUBPD, x.MULPS, x.MULPD, x.DIVPS, x.DIVPD, x.MINPS, x.MINPD, x.MAXPS, x.MAXPD,
			x.SQRTPS, x.SQRTPD, x.HADDPS, x.HADDPD, x.HSUBPS, x.HSUBPD, x.ADDSUBPS, x.ADDSUBPD,
			x.ROUNDPS, x.ROUNDPD, x.DPPS, x.DPPD, x.CVTDQ2PS, x.CVTPS2DQ, x.CVTTPS2DQ,
			x.ADDSS, x.ADDSD, x.SUBSS, x.SUBSD, x.MULSS, x.MULSD, x.DIVSS, x.DIVSD, x.MINSS, x.MINSD, x.MAXSS, x.MAXSD,
			x.SQRTSS, x.SQRTSD, x.ROUNDSS, x.ROUNDSD, x.CVTSS2SD, x.CVTSD2SS, x.COMISS, x.COMISD, x.UCOMISS, x.UCOMISD:
			fp[op] = true
		}
	}
	for _, op := range append([]x.Op{x.VCMPPS, x.VCMPPD, x.VCMPSS, x.VCMPSD, x.VCVTPS2PD, x.VCVTPD2PS, x.VCVTDQ2PD,
		x.VCVTPD2DQ, x.VCVTTPD2DQ, x.VCVTSI2SS, x.VCVTSI2SD, x.VCVTSS2SI, x.VCVTSD2SI, x.VCVTTSS2SI, x.VCVTTSD2SI,
		x.VCVTPH2PS, x.VCVTPS2PH}, fmaOps...) {
		fp[op] = true
	}
	for m := range vexForms {
		for pp := range vexForms[m] {
			for code := range vexForms[m][pp] {
				for k := range vexForms[m][pp][code] {
					f := &vexForms[m][pp][code][k]
					if fp[f.op] && f.mod != 0 {
						cases = append(cases, vexCase{byte(m + 1), byte(pp), byte(code), f})
					}
				}
			}
		}
	}
	sort.Slice(cases, func(i, j int) bool { return cases[i].f.op < cases[j].f.op })
	return
}

// legacyFP is instructions of SSE, without their ModRM byte, that the
// oracle has cases of too.
var legacyFP = [][]byte{
	{0x66, 0x0f, 0x3a, 0x40}, {0x66, 0x0f, 0x3a, 0x41}, // DPPS, DPPD
	{0x0f, 0x59}, {0x66, 0x0f, 0x58}, {0xf2, 0x0f, 0x5e}, {0xf3, 0x0f, 0x51}, // MULPS, ADDPD, DIVSD, SQRTSS
	{0xf2, 0x0f, 0x7c}, {0x66, 0x0f, 0xd0}, {0x0f, 0x5d}, {0x66, 0x0f, 0x5f}, // HADDPS, ADDSUBPD, MINPS, MAXPD
	{0x66, 0x0f, 0x3a, 0x08}, {0x66, 0x0f, 0x3a, 0x0b}, {0x0f, 0xc2}, {0xf2, 0x0f, 0xc2}, // ROUNDPS, ROUNDSD, CMPPS, CMPSD
	{0x0f, 0x5a}, {0x66, 0x0f, 0x5a}, {0xf3, 0x0f, 0xe6}, {0x66, 0x0f, 0xe6}, // CVTPS2PD, CVTPD2PS, CVTDQ2PD, CVTTPD2DQ
	{0xf2, 0x0f, 0x5a}, {0xf3, 0x0f, 0x5a}, {0x0f, 0x2f}, {0x66, 0x0f, 0x2e}, // CVTSD2SS, CVTSS2SD, COMISS, UCOMISD
	{0xf2, 0x0f, 0x2c}, {0xf2, 0x48, 0x0f, 0x2d}, {0xf3, 0x0f, 0x2d}, {0xf3, 0x48, 0x0f, 0x2c}, // CVTTSD2SI, CVTSD2SI, CVTSS2SI, CVTTSS2SI
	{0xf2, 0x0f, 0x2a}, {0xf3, 0x48, 0x0f, 0x2a}, // CVTSI2SD, CVTSI2SS, from EAX and RAX
}

// Numbers of half precision that conversions have rules of their own for.
var specialHalves = []uint16{0, 0x8000, 0x7c00, 0xfc00, 0x7e00, 0x7d00, 0xfe01, 0x0001, 0x03ff, 0x0400, 0x7bff, 0x3c00, 0xbc00, 0x3555}

// fpNumbers fills b with numbers of n bytes, special ones mostly.
func fpNumbers(rng *rand.Rand, b []byte, n int) {
	for at := 0; at+n <= len(b); at += n {
		var v uint64
		switch k := rng.IntN(10); {
		case k < 4 && n == 8:
			v = specialDoubles[rng.IntN(len(specialDoubles))]
		case k < 4:
			v = uint64(specialFloats[rng.IntN(len(specialFloats))])
		case k < 5:
			// A denormal, or a number near the least normal one.
			v = rng.Uint64() & (1<<(8*n-11) - 1)
			if n == 4 {
				v = rng.Uint64() & (1<<24 - 1)
			}
			v |= uint64(rng.IntN(2)) << (8*n - 1)
		case k < 6:
			// Near the largest.
			v = Mask(n) >> 1 &^ uint64(rng.IntN(1<<20))
			if n == 4 {
				v = 0x7f7fffff - uint64(rng.IntN(1<<12))
			}
			v |= uint64(rng.IntN(2)) << (8*n - 1)
		case k < 7:
			v = uint64(specialHalves[rng.IntN(len(specialHalves))]) | uint64(specialHalves[rng.IntN(len(specialHalves))])<<16
		case k < 9:
			// Of ordinary size: exponents near the middle.
			v = rng.Uint64() & Mask(n)
			if n == 8 {
				v = v&^(0x7ff<<52) | uint64(1023-30+rng.IntN(60))<<52
			} else {
				v = v&^(0xff<<23) | uint64(127-20+rng.IntN(40))<<23
			}
		default:
			v = rng.Uint64() & Mask(n)
		}
		setLane(b[at:], n, v)
	}
}

func fpCases(seed uint64, count int) []fpCase {
	rng := rand.New(rand.NewPCG(seed, 11))
	forms := fpForms()
	var cases []fpCase
	for k := range count {
		vc := forms[k%len(forms)]
		f := vc.f
		l := byte(rng.IntN(2))
		switch f.l {
		case l0, lIG:
			l = byte(rng.IntN(2)) & b2u8(f.l == lIG)
		case l1:
			l = 1
		}
		w := byte(rng.IntN(2))
		switch f.w {
		case w0:
			w = 0
		case w1:
			w = 1
		}
		vvvv, imm := byte(0), -1
		for _, kind := range f.args[:f.n] {
			switch kind {
			case oH, oHx:
				vvvv = 1
			case oI:
				imm = rng.IntN(256)
			case oL:
				imm = 3<<4 | rng.IntN(16)
			}
		}
		reg, rm := byte(0), byte(2)
		if f.args[0] == oE || f.args[0] == oEq || f.args[f.n-1] == oE || f.args[f.n-1] == oEq {
			rm = 0
		}
		if f.args[0] == oU || f.args[0] == oUx || f.args[0] == oW || f.args[0] == oWx {
			// The destination is in ModRM.rm (VCVTPS2PH): the source in reg.
			reg, rm = 2, 0
		}
		code := []byte{0xc4, 0xe0 | vc.m, w<<7 | (^vvvv&15)<<3 | l<<2 | vc.pp, vc.code, 0xc0 | reg<<3 | rm}
		if imm >= 0 {
			code = append(code, byte(imm))
		}
		if k%8 == 7 {
			// One of SSE that VEX's run as theirs: XMM0 and XMM2.
			code = append([]byte{}, legacyFP[rng.IntN(len(legacyFP))]...)
			if code[len(code)-1] == 0x2a {
				code = append(code, 0xc0) // from RAX
			} else {
				code = append(code, 0xc2)
			}
			if bytes.Contains(code, []byte{0x0f, 0x3a}) || code[len(code)-2] == 0xc2 {
				code = append(code, byte(rng.IntN(256)))
			}
		}
		var c fpCase
		c.code = code
		for r := range c.ymm {
			fpNumbers(rng, c.ymm[r][:], 4+4*rng.IntN(2))
		}
		c.rax = []uint64{0, 1, ^uint64(0), 1 << 31, 1 << 63, 1<<53 + 1, 1<<24 + 1, rng.Uint64(), uint64(rng.Int32())}[rng.IntN(9)]
		c.mxcsr = 0x1f80 | uint32(rng.IntN(4))<<13
		if rng.IntN(5) == 0 {
			c.mxcsr |= mxcsrDAZ
		}
		if rng.IntN(5) == 0 {
			c.mxcsr |= mxcsrFTZ
		}
		switch k := rng.IntN(20); {
		case k < 5:
			c.mxcsr &^= 1 << (7 + rng.IntN(6)) // one exception not masked
		case k < 7:
			c.mxcsr &^= uint32(rng.IntN(64)) << 7
		}
		if rng.IntN(8) == 0 {
			c.mxcsr |= uint32(rng.IntN(64))
		}
		cases = append(cases, c)
	}
	return cases
}

func b2u8(b bool) byte {
	if b {
		return 1
	}
	return 0
}

func (c *fpCase) bytes() []byte {
	var b [fpCaseSize]byte
	b[0] = byte(len(c.code))
	copy(b[1:16], c.code)
	for r := range c.ymm {
		copy(b[16+32*r:], c.ymm[r][:])
	}
	le.PutUint64(b[144:], c.rax)
	le.PutUint32(b[152:], c.mxcsr)
	return b[:]
}

const fpOracleCount = 200000

// fpOracleSeed is the seed of the cases: ROOMETTE_FP_SEED, or 1.
func fpOracleSeed() uint64 {
	if s, err := strconv.ParseUint(os.Getenv("ROOMETTE_FP_SEED"), 10, 64); err == nil {
		return s
	}
	return 1
}

func TestFPCases(t *testing.T) {
	out := os.Getenv("ROOMETTE_FP_CASES")
	if out == "" || os.Getenv("ROOMETTE_FP_RESULTS") != "" {
		t.Skip("ROOMETTE_FP_CASES names the file to write")
	}
	withV3(t)
	var b bytes.Buffer
	for _, c := range fpCases(fpOracleSeed(), fpOracleCount) {
		b.Write(c.bytes())
	}
	if err := os.WriteFile(out, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fpRun runs a case on c, and returns what fpprobe.c records, with only
// the flags of RFLAGS that instructions compute.
func fpRun(c *CPU, m *testMemory, r *registers, fc *fpCase) []byte {
	clear(m.page[0][:32])
	copy(m.page[0][:], fc.code)
	copy(m.page[0][len(fc.code):], []byte{0x0f, 0x0b})
	c.Flush(0, 0)
	r.rip, r.flags, r.gpr[0], r.mxcsr = 0, 0x202, fc.rax, fc.mxcsr
	r.zmm = [32][64]byte{}
	for i := range fc.ymm {
		copy(r.zmm[i][:], fc.ymm[i][:])
	}
	var out [fpResultSize]byte
	sig, at := uint32(4), uint32(r.rip)
	switch run(c, 1<<20) {
	case fpe:
		sig = 8
		at = uint32(le.Uint64(c.ram[56:])) << 16
	case EvBudget, illegal:
		at = uint32(r.rip)
	default:
		sig = 0xff
	}
	le.PutUint32(out[0:], sig)
	le.PutUint32(out[4:], at)
	le.PutUint32(out[8:], r.mxcsr)
	le.PutUint32(out[12:], uint32(r.flags&ArithmeticFlags))
	le.PutUint64(out[16:], r.gpr[0])
	for i := range 4 {
		copy(out[24+32*i:], r.zmm[i][:])
	}
	return out[:]
}

// fpFlagsDiffer reports whether translated code may raise other exceptions
// than the processor, as on an ARM64 host without the alternate handling of
// floating point (README).
var fpFlagsDiffer = func() bool { return false }

// fpProblems gathers the cases where got is not what the processor
// recorded, by instruction.
type fpProblems map[string][]string

func (p fpProblems) add(fc *fpCase, want, got []byte, who string) {
	i, _ := Decode(fc.code)
	var what []string
	if !bytes.Equal(want[:8], got[:8]) {
		what = append(what, fmt.Sprintf("signal %d at %#x, %s %d at %#x", le.Uint32(want), le.Uint32(want[4:]), who, le.Uint32(got), le.Uint32(got[4:])))
	}
	if !bytes.Equal(want[8:12], got[8:12]) {
		what = append(what, fmt.Sprintf("mxcsr %#x, %s %#x", le.Uint32(want[8:]), who, le.Uint32(got[8:])))
	}
	if !bytes.Equal(want[12:24], got[12:24]) {
		what = append(what, fmt.Sprintf("flags %#x rax %#x, %s %#x %#x", le.Uint32(want[12:]), le.Uint64(want[16:]), who, le.Uint32(got[12:]), le.Uint64(got[16:])))
	}
	for reg := range 4 {
		if a, b := want[24+32*reg:56+32*reg], got[24+32*reg:56+32*reg]; !bytes.Equal(a, b) {
			what = append(what, fmt.Sprintf("ymm%d %x, %s %x", reg, a, who, b))
		}
	}
	var in []string
	for reg := range 4 {
		in = append(in, fmt.Sprintf("%x", fc.ymm[reg]))
	}
	p[i.Op.String()] = append(p[i.Op.String()], fmt.Sprintf("% x  %v mxcsr %#x rax %#x\n      in %s\n      %s",
		fc.code, i, fc.mxcsr, fc.rax, strings.Join(in, " "), strings.Join(what, "\n      ")))
}

func (p fpProblems) report(t *testing.T) {
	var names []string
	for k := range p {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v := p[k]
		t.Errorf("%s: %d, e.g.\n  %s", k, len(v), strings.Join(v[:min(vexShow, len(v))], "\n  "))
	}
}

// fpHash is what testdata/fp_epyc.gz keeps of a result.
func fpHash(b []byte) uint32 {
	h := fnv.New32a()
	h.Write(b)
	return h.Sum32()
}

// TestFPOracle compares the interpreter with what testdata/fpprobe.c
// printed, or with ROOMETTE_FP_NATIVE=1 the engine: on an ARM64 host what
// it translates, and with ROOMETTE_FP_BASELINE=1 too what it translates
// without the host's optional features. With ROOMETTE_FP_GOLDEN=file it writes the hashes of the
// first fpGoldenCount results there as TestFPGolden reads them.
func TestFPOracle(t *testing.T) {
	file := os.Getenv("ROOMETTE_FP_RESULTS")
	if file == "" {
		t.Skip("ROOMETTE_FP_RESULTS names what testdata/fpprobe.c printed")
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	c, m, r := v3CPU(t)
	who := "interpreter"
	if os.Getenv("ROOMETTE_FP_NATIVE") == "1" {
		c.EnableNative()
		who = "engine"
	}
	if os.Getenv("ROOMETTE_FP_BASELINE") == "1" {
		fpBaseline(t)
	}
	cases := fpCases(fpOracleSeed(), fpOracleCount)
	problems := fpProblems{}
	agree := 0
	for k := range cases {
		if (k+1)*fpResultSize > len(want) {
			break
		}
		w := want[k*fpResultSize : (k+1)*fpResultSize]
		le.PutUint32(w[12:], le.Uint32(w[12:])&uint32(ArithmeticFlags))
		got := fpRun(c, m, r, &cases[k])
		if os.Getenv("ROOMETTE_FP_BASELINE") == "1" && le.Uint32(w) == le.Uint32(got) {
			// Without the alternate handling the host flags its own
			// exceptions in MXCSR (maskExceptionFlags).
			w, got = bytes.Clone(w), bytes.Clone(got)
			le.PutUint32(w[8:], le.Uint32(w[8:])&^0x3f)
			le.PutUint32(got[8:], le.Uint32(got[8:])&^0x3f)
		}
		if bytes.Equal(w, got) {
			agree++
		} else {
			problems.add(&cases[k], w, got, who)
		}
	}
	problems.report(t)
	t.Logf("the processor agrees on %d of %d; %d instructions translated", agree, len(want)/fpResultSize, c.NativeInstructions)
	if out := os.Getenv("ROOMETTE_FP_GOLDEN"); out != "" {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		var head [12]byte
		le.PutUint64(head[:], fpOracleSeed())
		le.PutUint32(head[8:], fpGoldenCount)
		z.Write(head[:])
		for k := range fpGoldenCount {
			var h [4]byte
			le.PutUint32(h[:], fpHash(want[k*fpResultSize:(k+1)*fpResultSize]))
			z.Write(h[:])
		}
		z.Close()
		if err := os.WriteFile(out, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const fpGoldenCount = 20000

// TestFPGolden runs cases of the oracle on the interpreter and, on an
// arm64 host, translated, and compares them with the hashes of what an
// AMD EPYC (Zen 4) recorded: testdata/fp_epyc.gz. A difference shows the
// result here and, where the interpreter agrees with the processor, the
// interpreter's as the processor's.
func TestFPGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/fp_epyc.gz")
	if err != nil {
		t.Fatal(err)
	}
	z, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil || len(b) < 12 {
		t.Fatal("testdata/fp_epyc.gz", err)
	}
	seed, count := le.Uint64(b), int(le.Uint32(b[8:]))
	hashes := b[12:]
	if len(hashes) != 4*count {
		t.Fatal("testdata/fp_epyc.gz is short")
	}
	withV3(t)
	cases := fpCases(seed, count)
	interpreted := make([][]byte, count)
	{
		c, m, r := bareCPU()
		c.SetISA(^uint64(0))
		r.xcr0 = 7
		problems := fpProblems{}
		for k := range cases {
			got := fpRun(c, m, r, &cases[k])
			if fpHash(got) == le.Uint32(hashes[4*k:]) {
				interpreted[k] = got
			} else {
				problems.add(&cases[k], make([]byte, fpResultSize), got, "interpreter")
			}
		}
		c.Close()
		problems.report(t)
	}
	if runtime.GOARCH != "arm64" {
		// On amd64 the processor runs them: its own.
		return
	}
	c, m, r := bareCPU()
	defer c.Close()
	c.SetISA(^uint64(0))
	r.xcr0 = 7
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	problems := fpProblems{}
	for k := range cases {
		got := fpRun(c, m, r, &cases[k])
		if fpHash(got) == le.Uint32(hashes[4*k:]) {
			continue
		}
		want := interpreted[k]
		if want != nil && fpFlagsDiffer() {
			// The same but for the exceptions raised.
			g := append([]byte(nil), got...)
			le.PutUint32(g[8:], le.Uint32(g[8:])&^0x3f|le.Uint32(want[8:])&0x3f)
			if bytes.Equal(g, want) {
				continue
			}
		}
		if want == nil {
			want = make([]byte, fpResultSize)
		}
		problems.add(&cases[k], want, got, "translated")
	}
	problems.report(t)
	t.Logf("%d cases, %d instructions translated", count, c.NativeInstructions)
}
