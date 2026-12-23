package x64

import (
	"testing"

	"golang.org/x/sys/cpu"
)

func TestHostISA(t *testing.T) {
	isa := HostISA()
	for _, f := range []struct {
		name string
		isa  uint64
		has  bool
	}{
		{"SSE3", IsaSSE3, cpu.X86.HasSSE3}, {"SSSE3", IsaSSSE3, cpu.X86.HasSSSE3}, {"SSE4.1", IsaSSE41, cpu.X86.HasSSE41},
		{"SSE4.2", IsaSSE42, cpu.X86.HasSSE42}, {"POPCNT", IsaPOPCNT, cpu.X86.HasPOPCNT}, {"CX16", IsaCX16, cpu.X86.HasCX16},
		{"BMI1", IsaBMI1, cpu.X86.HasBMI1}, {"BMI2", IsaBMI2, cpu.X86.HasBMI2}, {"AVX", isaAVX, cpu.X86.HasAVX},
		{"AVX2", isaAVX2, cpu.X86.HasAVX2}, {"FMA", isaFMA, cpu.X86.HasFMA}, {"F16C", isaF16C, hostF16C() && cpu.X86.HasAVX},
		{"AVX-512", V4ISA, hostV4ISA() != 0},
	} {
		if got := isa&f.isa == f.isa; got != f.has {
			t.Errorf("%s: %t, x/sys/cpu says %t", f.name, got, f.has)
		}
	}
}
