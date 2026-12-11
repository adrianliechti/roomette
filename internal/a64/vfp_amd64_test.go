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

// TestHalfConversionsTranslated runs the conversions between halves and
// singles or doubles that a host with F16C translates, each on its own,
// since FPSR's flags of one would hide another's: with ordinary numbers
// none may leave translated code, and with the edges (NaNs, infinities,
// subnormals, results too large or too small for a half, results that are
// tiny before rounding but not after) the results and FPSR have to be the
// interpreter's, where the reference takes over.
func TestHalfConversionsTranslated(t *testing.T) {
	if !hostF16C {
		t.Skip("the host has no F16C")
	}
	set := func(v1, v2 v128) func(m *machine) {
		return func(m *machine) {
			v := m.ram[testRegs+RegV:]
			copy(v[16:], v1[:])
			copy(v[32:], v2[:])
			copy(v[16*7:], v1[:]) // what FCVTN2 and FCVTL2 keep, and FCVTN clears
		}
	}
	// Each read as halves and as singles: zeros and normal numbers either
	// way, which convert to normal numbers.
	ordinary := [2]v128{halves(0x3c00_c500_4248_3555, 0x3fc00000_40100000), halves(0x3f000000_3f800000, 0x40000000_3ff80000)}
	edges := map[string][2]v128{
		"nans":       {halves(0x7e00_fe01_7c01_7d55, 0x7fc00001_ff800001), halves(0x7c00_fc00_0001_8000, 0x7f800000_ff800000)},
		"subnormals": {halves(0x0001_83ff_0200_8000, 0x33000000_00400000), halves(0x03ff_0001_8001_0000, 0x38800000_b87fe000)},
		"large":      {halves(0x7bff_fbff_7800_77ff, 0x477ff000_c77ff000), halves(0x7a00_4000_c000_0000, 0x477fe000_47800000)},
		"rounding":   {halves(0x3c01_3bff_0400_0401, 0x3f801000_3f802000), halves(0x0000_0000_0000_0000, 0x3f803000_387fc000)},
		// Singles just below a half's smallest normal number that round up
		// to it: tiny before rounding, where Arm sets UFC, and not after,
		// where x86 sets no UE.
		"tiny": {halves(0x3c00_0000_387ff000, 0x40000000_3f800000), halves(0x3f800000_b87ff800, 0x387fffff_387ff001)},
	}
	for _, form := range []struct {
		name string
		inst uint32
	}{
		{"fcvtl v7.4s, v1.4h", 0x0e217827},
		{"fcvtl2 v7.4s, v1.8h", 0x4e217827},
		{"fcvtn v7.4h, v1.4s", 0x0e216827},
		{"fcvtn2 v7.8h, v2.4s", 0x4e216847},
		{"fcvt s7, h1", 0x1ee24027},
		{"fcvt d7, h2", 0x1ee2c047},
		{"fcvt h7, s1", 0x1e23c027},
	} {
		p := newTiers(t)
		p.load(form.inst, svc)
		p.run(form.name, set(ordinary[0], ordinary[1]))
		if n := p.left(); n != 0 {
			t.Errorf("%s left translated code: %v", form.name, p.tr.e.Stats.Why)
		}
		for name, regs := range edges {
			p.run(form.name+", "+name, set(regs[0], regs[1]))
		}
	}
}
