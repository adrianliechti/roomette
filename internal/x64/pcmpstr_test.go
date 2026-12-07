//go:build amd64 || arm64

package x64

import (
	"math/rand/v2"
	"testing"
)

// Every control of the four packed string comparisons, on registers and on
// memory, agrees with the interpreter: the index or the mask, and the
// flags. On an x86-64 host the translated instruction is the processor's.
func TestPackedStringCompare(t *testing.T) {
	letters := []byte{0, 'a', 'b', 'c', 1, 0x7f, 0x80, 0xff}
	for _, op := range []struct {
		name string
		code []byte
	}{
		{"pcmpestrm", []byte{0x66, 0x0f, 0x3a, 0x60}},
		{"pcmpestri", []byte{0x66, 0x0f, 0x3a, 0x61}},
		{"pcmpestri64", []byte{0x66, 0x48, 0x0f, 0x3a, 0x61}},
		{"pcmpistrm", []byte{0x66, 0x0f, 0x3a, 0x62}},
		{"pcmpistri", []byte{0x66, 0x0f, 0x3a, 0x63}},
	} {
		for _, modrm := range []byte{0xc1, 0x02} { // xmm0, xmm1; xmm0, [rdx]
			// One pair of processors for all the controls: the kernel
			// says that it changed the code, as it would.
			code := append(append([]byte{}, op.code...), modrm, 0)
			var cpus [2]*CPU
			var mems [2]*testMemory
			var regs [2]*registers
			for k := range 2 {
				cpus[k], mems[k], regs[k] = snippetCPU(t, k == 1, 0, code, false, 1)
			}
			for control := range 128 {
				for k := range 2 {
					mems[k].page[0][len(code)-1] = byte(control)
					cpus[k].Flush(0, 1<<12)
				}
				rng := rand.New(rand.NewPCG(uint64(control), uint64(modrm)))
				for round := range 40 {
					// Strings of a few letters, which end in the
					// register or not.
					var s [2][16]byte
					zero := rng.IntN(4)
					for v := range s {
						for j := range s[v] {
							s[v][j] = letters[rng.IntN(len(letters))]
							if zero == 0 && s[v][j] == 0 {
								s[v][j] = 'a'
							}
						}
					}
					lengths := [2]uint64{uint64(rng.IntN(41) - 20), uint64(rng.IntN(41) - 20)}
					if rng.IntN(8) == 0 {
						lengths[0] = rng.Uint64()
					}
					for k := range 2 {
						r := regs[k]
						snippetRegisters(r, 0, uint64(round))
						copy(r.zmm[0][:16], s[0][:])
						copy(r.zmm[1][:16], s[1][:])
						copy(mems[k].page[2][:16], s[1][:])
						r.gpr[0], r.gpr[2] = lengths[0], 0x2000
						if modrm == 0xc1 {
							r.gpr[2] = lengths[1]
						}
						if ev := run(cpus[k], 1000); ev != gpf {
							t.Fatalf("%s %#x: event %d at %#x", op.name, control, ev, r.rip)
						}
					}
					ri, rn := regs[0], regs[1]
					if ri.gpr != rn.gpr || ri.zmm[0] != rn.zmm[0] || ri.flags != rn.flags {
						t.Fatalf("%s %#x modrm %#x: %x and %x, lengths %d %d:\nrcx %#x xmm0 %x flags %#x\nthe interpreter's rcx %#x xmm0 %x flags %#x",
							op.name, control, modrm, s[0], s[1], int64(lengths[0]), int64(lengths[1]),
							rn.gpr[1], rn.zmm[0][:16], rn.flags, ri.gpr[1], ri.zmm[0][:16], ri.flags)
					}
				}
			}
			if cpus[1].NativeInstructions < 128*40 {
				t.Fatalf("%s: %d instructions ran translated", op.name, cpus[1].NativeInstructions)
			}
		}
	}
}
