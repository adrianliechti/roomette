package a64

import "testing"

// TestVectorFPTranslated runs one of each form of AdvSIMD's floating point
// that the translator does on vectors, with ordinary numbers, and none of
// them may leave translated code. TestFPExtensions compares them with the
// interpreter on all sorts of numbers and modes.
func TestVectorFPTranslated(t *testing.T) {
	if !hostFMA {
		t.Skip("the host has no FMA")
	}
	p := newTiers(t)
	p.load(
		0x4e22d420, // fadd v0.4s, v1.4s, v2.4s
		0x4ee2d423, // fsub v3.2d, v1.2d, v2.2d
		0x2e22dc24, // fmul v4.2s, v1.2s, v2.2s
		0x6e22fc25, // fdiv v5.4s, v1.4s, v2.4s
		0x6ea2d426, // fabd v6.4s, v1.4s, v2.4s
		0x4e22cc27, // fmla v7.4s, v1.4s, v2.4s
		0x4ee2cc28, // fmls v8.2d, v1.2d, v2.2d
		0x6e22d429, // faddp v9.4s, v1.4s, v2.4s
		0x2e22d42a, // faddp v10.2s, v1.2s, v2.2s
		0x4e22f42b, // fmax v11.4s, v1.4s, v2.4s
		0x4ee2c42c, // fminnm v12.2d, v1.2d, v2.2d
		0x6e22e42d, // fcmge v13.4s, v1.4s, v2.4s
		0x6ee2ec2e, // facgt v14.2d, v1.2d, v2.2d
		0x4ea0f82f, // fabs v15.4s, v1.4s
		0x6ee0f850, // fneg v16.2d, v2.2d
		0x6ea1f831, // fsqrt v17.4s, v1.4s
		0x4e219832, // frintm v18.4s, v1.4s
		0x4ee19853, // frintz v19.2d, v2.2d
		0x4e21d834, // scvtf v20.4s, v1.4s
		0x4ea1b835, // fcvtzs v21.4s, v1.4s
		0x4ea0e836, // fcmlt v22.4s, v1.4s, #0.0
		0x0e617837, // fcvtl v23.2d, v1.2s
		0x0e616858, // fcvtn v24.2s, v2.2d
		0x4fa29839, // fmul v25.4s, v1.4s, v2.s[3]
		0x4fc2183a, // fmla v26.2d, v1.2d, v2.d[1]
		0x5f82183b, // fmla s27, s1, v2.s[2]
		0x6e30c83c, // fmaxnmv s28, v1.4s
		0x6eb0f83d, // fminv s29, v1.4s
		0x7e30d83e, // faddp s30, v1.2s
		0x7e70d85f, // faddp d31, v2.2d
		0x1e224820, // fmax s0, s1, s2
		0x1e627823, // fminnm d3, d1, d2
		0x5e140424, // mov s4, v1.s[2]
		0x5e180445, // mov d5, v2.d[1]
		svc,
	)
	p.run("translated", func(m *machine) {
		v := m.ram[testRegs+RegV:]
		v1 := words(0x3fc00000, 0x40100000, 0x40400000, 0x3f400000) // 1.5, 2.25, 3, 0.75
		v2 := words(0x3f800000, 0x40040000, 0x40000000, 0x3ff80000) // as doubles, about 2.5 and 1.5
		copy(v[16:], v1[:])
		copy(v[32:], v2[:])
		for r := 7; r < 32; r++ {
			copy(v[16*r:], v[16:32])
		}
	})
	if n := p.left(); n != 0 || p.tr.e.Stats.Why != [4]uint64{} {
		t.Errorf("%d instructions left translated code: %x, %v", n, p.tr.e.Stats.Steps, p.tr.e.Stats.Why)
	}
}
