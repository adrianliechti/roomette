package x64

import "testing"

// A guest that an accelerator keeps the host's AVX-512 from has its code
// translated all the same, and AVX-512's instructions are undefined there as
// they are on the processor without its state.
func TestHiddenAVX512(t *testing.T) {
	withV4(t)
	if !hostZMM() {
		t.Skip("the host has no AVX-512")
	}
	randomISA = SupportedISA &^ V4ISA
	defer func() { randomISA = 0 }()
	if !Translatable(randomISA) || Translatable(randomISA&^isaFMA) || Translatable(SupportedISA&^isaAVX512BW) {
		t.Fatal("wrong features have a translator")
	}
	t.Run("VEX", func(t *testing.T) { randomProgramsOf(t, 2000, randomVEXCode) })
	t.Run("SSE", func(t *testing.T) { randomProgramsOf(t, 1000, randomCode) })
	t.Run("AVX-512", func(t *testing.T) {
		pair := newRandomPair(t)
		defer pair.close()
		for name, inst := range map[string][]byte{
			"VPADDD zmm": {0x62, 0xf1, 0x7d, 0x48, 0xfe, 0xc0},
			"VPADDD xmm": {0x62, 0xf1, 0x7d, 0x08, 0xfe, 0xc0},
			"KMOVW":      {0xc5, 0xf8, 0x92, 0xc0},
			"KXNORW":     {0xc5, 0xfc, 0x46, 0xc0},
		} {
			// inc %rax first, which is translated.
			code := &randomProgram{b: append([]byte{0x48, 0xff, 0xc0}, inst...)}
			pair.load(code, 1)
			for i, c := range pair.c {
				r := pair.r[i]
				*r = registers{fpuCW: 0x37f, fpuTW: 0xffff}
				snippetRegisters(r, 0, 1)
				r.xcr0, r.flags = 7, 0x202
				before := c.NativeInstructions
				if ev := run(c, 100); ev != illegal || r.rip != 3 {
					t.Errorf("%s, CPU %d: event %d at %#x", name, i, ev, r.rip)
				}
				if i == 1 && c.NativeInstructions == before {
					t.Errorf("%s: nothing was translated", name)
				}
			}
		}
	})
}
