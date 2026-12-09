package x64

import (
	"strconv"
	"testing"
)

// The interpreter's loads and stores, which Copy of internal/mmu makes: a
// loop of one store and one load of each size, without the translator.
func BenchmarkInterpreterAccess(b *testing.B) {
	for _, a := range []struct {
		size        int
		store, load []byte
	}{
		{1, []byte{0x88, 0x07}, []byte{0x8a, 0x07}},              // mov [rdi], al; mov al, [rdi]
		{2, []byte{0x66, 0x89, 0x07}, []byte{0x66, 0x8b, 0x07}},  // mov [rdi], ax; mov ax, [rdi]
		{4, []byte{0x89, 0x07}, []byte{0x8b, 0x07}},              // mov [rdi], eax; mov eax, [rdi]
		{8, []byte{0x48, 0x89, 0x07}, []byte{0x48, 0x8b, 0x07}},  // mov [rdi], rax; mov rax, [rdi]
		{16, []byte{0x0f, 0x11, 0x07}, []byte{0x0f, 0x10, 0x07}}, // movups [rdi], xmm0; movups xmm0, [rdi]
	} {
		b.Run(strconv.Itoa(a.size), func(b *testing.B) {
			c, m, r := testCPU(b)
			// loop: the store; the load; dec ecx; jnz loop; hlt
			code := append(append([]byte{}, a.store...), a.load...)
			code = append(code, 0xff, 0xc9, 0x75, byte(-(len(code) + 4)), 0xf4)
			copy(m.page[0][:], code)
			const n = 1 << 12
			for b.Loop() {
				r.rip, r.gpr[1], r.gpr[7] = 0, n, 2*4096+0x800
				for r.rip != uint64(len(code)-1) {
					run(c, 1<<30)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/pair")
		})
	}
}
