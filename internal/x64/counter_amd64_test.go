package x64

import (
	"encoding/hex"
	"math/bits"
	"testing"
)

func callClock(code, data uintptr, id uint32, at uint64) (result, host uint64)

// The native clock has the time that the counter gives, for as long as the
// host need not be asked, and leaves everything else to the host.
func TestClock(t *testing.T) {
	const scale, every = 3<<32 + 12345, 1 << 40
	mem := make([]byte, 4096)
	now := func() uint64 {
		high, low := bits.Mul64(Counter(), scale)
		return high<<32 | low>>32
	}
	offset := now()
	c := NewClock(mem, scale, offset)
	c.every = every
	code, data := c.Native()
	for _, at := range []uint64{0, 8, 1001, 4088} {
		for id := uint32(1); id <= 3; id++ {
			c.Asked(now() - offset)
			from := now() - offset
			if result, host := callClock(code, data, id, at); result != 0 || host != 0 {
				t.Fatalf("clock %d at %d: result %d, host %d", id, at, result, host)
			}
			if got, to := le.Uint64(mem[at:]), now()-offset; got < from || got > to {
				t.Errorf("clock %d has %d, want one from %d to %d", id, got, from, to)
			}
		}
	}
	clear(mem)
	asks := func(what string, id uint32, at uint64) {
		t.Helper()
		if _, host := callClock(code, data, id, at); host == 0 {
			t.Errorf("%s: the host is not asked", what)
		}
		for i, b := range mem {
			if b != 0 {
				t.Fatalf("%s: a store at %d", what, i)
			}
		}
	}
	c.Asked(now() - offset)
	asks("the time of day", 0, 8)
	asks("another clock", 4, 8)
	asks("past the memory", 1, 4089)
	asks("far past the memory", 1, 1<<63)
	c.Asked(now() - offset - every)
	asks("after a while", 1, 8)
	c.Asked(now() - offset + every)
	asks("a time that is to come", 1, 8)
}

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
