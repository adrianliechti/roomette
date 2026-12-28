package x64

import (
	"encoding/hex"
	"testing"
)

// With the CPU's own counter RDTSC and RDTSCP run in place, between reads of
// it from here, and still have CPU 0 and change no other register or flag.
func TestSnippetCounter(t *testing.T) {
	// cmp rax,rbx; rdtsc; mov esi,eax; mov edi,edx; mov ecx,5; rdtscp; setc bl
	code, err := hex.DecodeString("4839d80f3189c689d7b9050000000f01f90f92c3")
	if err != nil {
		t.Fatal(err)
	}
	for _, native := range []bool{false, true} {
		c, _, r := snippetCPU(t, native, 0, code, false, 1)
		c.UseCounter()
		for range 100 {
			snippetRegisters(r, 0, 1)
			want := *r
			carry := want.gpr[0] < want.gpr[3]
			before := Counter()
			if ev := run(c, 1000); ev != gpf {
				t.Fatalf("event %d at %#x", ev, r.rip)
			}
			after := Counter()
			first, second := r.gpr[7]<<32|r.gpr[6], r.gpr[2]<<32|r.gpr[0]
			if first < before || second < first || after < second || r.gpr[1] != 0 {
				t.Fatalf("native %t: %d, %d on CPU %d, between %d and %d", native, first, second, r.gpr[1], before, after)
			}
			want.gpr[0], want.gpr[1], want.gpr[2], want.gpr[6], want.gpr[7] = r.gpr[0], 0, r.gpr[2], r.gpr[6], r.gpr[7]
			want.gpr[3] &^= 0xff
			if carry {
				want.gpr[3] |= 1
			}
			if want.gpr != r.gpr {
				t.Fatalf("native %t: registers %x, want %x", native, r.gpr, want.gpr)
			}
		}
		if native && c.NativeInstructions != 100*7 {
			t.Errorf("%d instructions ran translated, not all", c.NativeInstructions)
		}
		c.Close()
	}
}
