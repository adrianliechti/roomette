//go:build arm64

package x64

import (
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"testing"
)

// mxcsrRun runs code from the given registers on both and returns the
// registers each ends with (MXCSR without its status bits masked).
func mxcsrRun(t *testing.T, code string, setup func(r *registers)) (ri, rn registers) {
	t.Helper()
	b, err := hex.DecodeString(strings.Join(strings.Fields(code), ""))
	if err != nil {
		t.Fatal(err)
	}
	// A NOP first, which runs translated also where the translation of
	// the instruction leaves a number to the interpreter.
	b = append([]byte{0x90}, b...)
	ci, _, rip := snippetCPU(t, false, 0, b, false, 1)
	cn, _, rnp := snippetCPU(t, true, 0, b, false, 1)
	defer ci.Close()
	defer cn.Close()
	snippetRegisters(rip, 0, 1)
	snippetRegisters(rnp, 0, 1)
	setup(rip)
	setup(rnp)
	if ei, en := run(ci, 100000), run(cn, 100000); ei != gpf || en != gpf {
		t.Fatalf("events %d %d", ei, en)
	}
	if cn.NativeInstructions == 0 {
		t.Fatal("nothing ran translated")
	}
	return *rip, *rnp
}

// CVTTSD2SI and CVTSD2SI to a 32-bit register of a number that does not fit
// in 32 bits but does in 64 give 0x80000000 and raise the invalid-operation
// exception (MXCSR.IE).
func TestConvertCvtToInt32Invalid(t *testing.T) {
	for _, code := range []string{
		"f2 0f 2c c0", // cvttsd2si eax, xmm0
		"f2 0f 2d c0", // cvtsd2si eax, xmm0
		"f3 0f 2c c0", // cvttss2si eax, xmm0
		"f3 0f 2d c0", // cvtss2si eax, xmm0
	} {
		for f := range 2 {
			func() {
				if f == 1 {
					defer func(m, m2, afp bool) { hostFlagM, hostFlagM2, hostAFP = m, m2, afp }(hostFlagM, hostFlagM2, hostAFP)
					hostFlagM, hostFlagM2, hostAFP = false, false, false
				}
				ri, rn := mxcsrRun(t, code, func(r *registers) {
					r.zmm[0] = [64]byte{}
					if code[1] == '2' {
						le.PutUint64(r.zmm[0][:], 0x41e65a0bc0000000) // 3e9 as a double
					} else {
						le.PutUint32(r.zmm[0][:], 0x4f32d05e) // 3e9 as a float
					}
				})
				if ri.gpr[0] != rn.gpr[0] {
					t.Errorf("%s: eax %#x, interpreter %#x", code, rn.gpr[0], ri.gpr[0])
				}
				if ri.mxcsr&1 != rn.mxcsr&1 {
					t.Errorf("%s (features %d): MXCSR %#x, interpreter %#x (IE differs)", code, f, rn.mxcsr, ri.mxcsr)
				}
			}()
		}
	}
}

// CVTSD2SI of 1.5 is inexact and raises PE (MXCSR bit 5) on x86-64, as
// CVTTSD2SI does. The interpreter models no PE, so this is checked against
// the SDM.
func TestConvertCvtInexact(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"cvttsd2si", "f2 48 0f 2c c0"},
		{"cvtsd2si", "f2 48 0f 2d c0"},
	} {
		_, rn := mxcsrRun(t, tc.code, func(r *registers) {
			r.zmm[0] = [64]byte{}
			le.PutUint64(r.zmm[0][:], 0x3ff8000000000000) // 1.5
		})
		if rn.mxcsr&0x20 == 0 {
			t.Errorf("%s of 1.5: MXCSR %#x, PE clear", tc.name, rn.mxcsr)
		}
	}
}

// CVTTSD2SI eax of 3000000000.5: x86-64 raises IE only (an invalid
// conversion is not also inexact).
func TestConvertCvtt32OutOfRangeFlags(t *testing.T) {
	ri, rn := mxcsrRun(t, "f2 0f 2c c0", func(r *registers) {
		r.zmm[0] = [64]byte{}
		le.PutUint64(r.zmm[0][:], 0x41e65a0bc0100000) // 3000000000.5
	})
	t.Logf("eax %#x / %#x; MXCSR status translator %#x, interpreter %#x", rn.gpr[0], ri.gpr[0], rn.mxcsr&0x3f, ri.mxcsr&0x3f)
	if rn.mxcsr&0x3f != 1 {
		t.Errorf("MXCSR status %#x, want 0x1 (IE only)", rn.mxcsr&0x3f)
	}
}

// Conversions to 32 bits at the ends of their range agree with the
// interpreter: the result and the invalid operation.
func TestConvertInt32Bounds(t *testing.T) {
	for _, v := range []float64{2147483647, 2147483647.25, 2147483647.5, 2147483647.75, 2147483648, 2147483649,
		-2147483648, -2147483648.5, -2147483649, 1e300, -1e300, 0.5, -0.5, 1.5, 2.5} {
		for _, code := range []string{"f2 0f 2c c0", "f2 0f 2d c0", "f3 0f 2c c0", "f3 0f 2d c0"} {
			ri, rn := mxcsrRun(t, code, func(r *registers) {
				r.zmm[0] = [64]byte{}
				if code[1] == '2' {
					le.PutUint64(r.zmm[0][:], math.Float64bits(v))
				} else {
					le.PutUint32(r.zmm[0][:], math.Float32bits(float32(v)))
				}
			})
			if uint32(ri.gpr[0]) != uint32(rn.gpr[0]) || ri.mxcsr&1 != rn.mxcsr&1 {
				t.Errorf("%s of %v: eax %#x IE %d, the interpreter's %#x %d", code, v, uint32(rn.gpr[0]), rn.mxcsr&1, uint32(ri.gpr[0]), ri.mxcsr&1)
			}
		}
	}
}

// featureCase runs code on the interpreter and on the translator from the
// same registers and memory (as TestTranslatorMatchesInterpreter does),
// with setup applied to both register frames, and reports every
// difference. undefined is the mask of flags not compared.
type featureCase struct {
	name      string
	at        uint64
	code      string
	undefined uint64
	setup     func(r *registers)
	event     uint64 // expected event, gpf (the HLT) if 0
	features  int    // 0: host's; 1: baseline (no FlagM, FlagM2, AFP)
}

func featureRun(t *testing.T, rc featureCase) (problems []string) {
	t.Helper()
	code, err := hex.DecodeString(strings.Join(strings.Fields(rc.code), ""))
	if err != nil {
		t.Fatal(err)
	}
	if rc.features == 1 {
		defer func(m, m2, afp bool) { hostFlagM, hostFlagM2, hostAFP = m, m2, afp }(hostFlagM, hostFlagM2, hostAFP)
		hostFlagM, hostFlagM2, hostAFP = false, false, false
	}
	want := rc.event
	if want == 0 {
		want = gpf
	}
	for seed := range uint64(6) {
		ci, mi, ri := snippetCPU(t, false, rc.at, code, false, seed)
		cn, mn, rn := snippetCPU(t, true, rc.at, code, false, seed)
		defer ci.Close()
		defer cn.Close()
		for round := range 2 {
			snippetRegisters(ri, rc.at, seed)
			snippetRegisters(rn, rc.at, seed)
			if rc.setup != nil {
				rc.setup(ri)
				rc.setup(rn)
			}
			ei, en := run(ci, 100000), run(cn, 100000)
			if ei != want {
				problems = append(problems, fmt.Sprintf("seed %d round %d: interpreter event %d at %#x, want %d", seed, round, ei, ri.rip, want))
				return
			}
			if en != ei {
				problems = append(problems, fmt.Sprintf("seed %d round %d: event %d at %#x, interpreter %d at %#x", seed, round, en, rn.rip, ei, ri.rip))
				return
			}
			ri.mxcsr &^= 0x3f
			rn.mxcsr &^= 0x3f
			ri.flags &^= rc.undefined
			rn.flags &^= rc.undefined
			if *ri != *rn {
				s := fmt.Sprintf("seed %d round %d: rip %#x flags %#x, interpreter %#x %#x", seed, round, rn.rip, rn.flags, ri.rip, ri.flags)
				for g := range ri.gpr {
					if ri.gpr[g] != rn.gpr[g] {
						s += fmt.Sprintf("\n  r%d: %#x, interpreter %#x", g, rn.gpr[g], ri.gpr[g])
					}
				}
				for x := range ri.zmm {
					if ri.zmm[x] != rn.zmm[x] {
						s += fmt.Sprintf("\n  xmm%d: %x, interpreter %x", x, rn.zmm[x][:16], ri.zmm[x][:16])
					}
				}
				problems = append(problems, s)
				return
			}
			if mi.page != mn.page {
				for p := range mi.page {
					for i := range mi.page[p] {
						if mi.page[p][i] != mn.page[p][i] {
							problems = append(problems, fmt.Sprintf("seed %d round %d: memory at %#x is %#x, interpreter %#x", seed, round, p<<12|i, mn.page[p][i], mi.page[p][i]))
							return
						}
					}
				}
			}
			if string(ci.ram[24:64]) != string(cn.ram[24:64]) {
				problems = append(problems, fmt.Sprintf("seed %d round %d: budget/count/event %x, interpreter %x", seed, round, cn.ram[24:64], ci.ram[24:64]))
				return
			}
		}
		if cn.NativeInstructions == 0 {
			problems = append(problems, "nothing ran translated")
			return
		}
	}
	return
}

func TestFeatureCases(t *testing.T) {
	cases := []featureCase{
		{name: "call [rsp]", code: `48 8d 05 07 00 00 00  50  ff 14 24  eb 01  c3  58`},
		{name: "push [rsp]", code: `ff 34 24  58  58`},
		{name: "pop [rsp]", code: `50  8f 04 24  58`},
		{name: "pop [rsp+8]", code: `50 50  8f 44 24 08  58 58`},
		{name: "narrow shifts by large constants", code: `c0 e0 09  0f 92 c1  c0 eb 08  0f 92 c5  c0 fb 0f  0f 92 c2  66 c1 e0 11 0f 92 c6  66 c1 f8 14 0f 92 c7`, undefined: AF | OF},
		{name: "shld/shrd 32 with count 33", code: `0f a4 c3 21  0f 92 c1  0f ac c3 21  0f 92 c2`, undefined: AF},
		{name: "shld with count 0", code: `0f a4 c3 00  48 0f a4 c1 40`},
		{name: "shifts of the count register by CL", code: `b1 05  d3 e1  0f 92 c0  b1 21  48 d3 e9  0f 92 c4  b1 03  d2 e1  0f 92 c3  b1 07 d3 c1  0f 90 c7  b1 01 48 d3 c9 0f 90 c7`, undefined: AF | OF},
		{name: "high and low halves of xmm", code: `0f 12 c1  0f 16 ca  0f 12 12  66 0f 12 5a 08  0f 16 22  66 0f 16 6a 10  0f 13 72 20  0f 17 7a 28  66 0f 13 42 30  66 0f 17 4a 38`},
		{name: "indirect calls and jumps", code: `
			48 8d 05 12 00 00 00  48 89 02  ff d0  ff 12  48 8d 0d 0f 00 00 00  ff e1  90 90
			48 ff c3  c2 00 00  90  48 ff c6  c3  48 ff c7`},
		{name: "byte registers that need REX", code: `40 00 c6  40 88 e7  40 0f 94 c5  40 fe c4  40 d0 e6  40 86 f7`, undefined: AF},
		{name: "ret imm16", code: `48 8d 05 0d 00 00 00  50  48 83 ec 10  48 83 c4 10  ff e0  90  48 83 ec 20  e8 00 00 00 00  58  c2 20 00`},
	}
	for _, rc := range cases {
		for f := range 2 {
			rc.features = f
			if p := featureRun(t, rc); len(p) > 0 {
				t.Errorf("%s (features %d): %s", rc.name, f, strings.Join(p, "\n"))
			}
		}
	}
}

// CVTSD2SI and CVTSS2SI round as MXCSR says, whether the rounding is set at
// entry or by LDMXCSR inside translated code.
func TestConvertRoundingModes(t *testing.T) {
	values := []uint64{0x3ff8000000000000, 0xbff8000000000000, 0x4004000000000000, 0xc004000000000000, 0x41dfffffffe00000}
	rcBytes := map[uint32]string{0: "00 00", 1: "00 20", 2: "00 40", 3: "00 60"}
	for rc := range uint32(4) {
		for _, v := range values {
			for f := range 2 {
				rcase := featureCase{
					name: "entry", code: `f2 0f 2d c0  f2 48 0f 2d c8  f3 0f 2d d1`,
					setup: func(r *registers) {
						r.mxcsr = 0x1f80 | rc<<13
						r.zmm[0], r.zmm[1] = [64]byte{}, [64]byte{}
						le.PutUint64(r.zmm[0][:], v)
						le.PutUint32(r.zmm[1][:], 0x3fc00000) // 1.5f
					},
					features: f,
				}
				if p := featureRun(t, rcase); len(p) > 0 {
					t.Errorf("rc %d value %#x features %d: %s", rc, v, f, strings.Join(p, "\n"))
				}
				rcase.name = "ldmxcsr"
				// The stored MXCSR without PE, which the interpreter
				// does not keep.
				rcase.code = `c7 02 80 1f 00 00  81 0a ` + rcBytes[rc] + ` 00 00  0f ae 12  f2 0f 2d c0  f2 48 0f 2d c8  0f ae 5a 04  80 62 04 df`
				rcase.setup = func(r *registers) {
					r.zmm[0] = [64]byte{}
					le.PutUint64(r.zmm[0][:], v)
				}
				if p := featureRun(t, rcase); len(p) > 0 {
					t.Errorf("ldmxcsr rc %d value %#x features %d: %s", rc, v, f, strings.Join(p, "\n"))
				}
			}
		}
	}
}
