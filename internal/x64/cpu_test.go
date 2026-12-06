package x64

import (
	"bytes"
	"runtime"
	"testing"
	"unsafe"
	"weak"
)

type testMemory struct {
	page   [5][4096]byte
	access [5]uint8
}

func (*testMemory) SetAddressSpace(uint64, uint64) {}
func (m *testMemory) UserPage(addr uint64, access uint32) []byte {
	n := addr >> 12
	if n >= uint64(len(m.page)) || m.access[n]&(1<<access) == 0 {
		return nil
	}
	return m.page[n][:]
}

func testCPU(t testing.TB) (*CPU, *testMemory, *registers) {
	t.Helper()
	c, m, r := bareCPU()
	// Only what the test has not closed itself: a processor that it
	// closed and dropped is garbage before the test ends.
	w := weak.Make(c)
	t.Cleanup(func() {
		if c := w.Value(); c != nil {
			c.Close()
		}
	})
	return c, m, r
}

// bareCPU is testCPU for a test that makes many of them and closes each
// itself: one that a test cleans up stays in memory until the test ends.
func bareCPU() (*CPU, *testMemory, *registers) {
	m := &testMemory{}
	m.access = [5]uint8{5, 5, 3, 1, 3}
	c := New(make([]byte, 4096), m)
	r := c.frame(128)
	r.flags = 0x202
	r.fpuCW = 0x37f
	r.fpuTW = 0xffff
	r.mxcsr = 0x1f80
	r.xcr0 = taskXCR0()
	return c, m, r
}

// taskXCR0 is the XCR0 that the kernel gives a task: x87 and SSE, and the
// state of AVX and of AVX-512 where they are offered.
func taskXCR0() uint64 {
	switch {
	case SupportedISA&isaAVX512F != 0:
		return 0xe7
	case SupportedISA&isaAVX != 0:
		return 7
	}
	return 3
}

func run(c *CPU, left uint64) uint64 { le.PutUint64(c.ram[24:], left); return c.Run(0, 128) }

func TestRegisterFrame(t *testing.T) {
	var r registers
	if unsafe.Sizeof(r) != frameBytes || frameBytes != 2624 || unsafe.Offsetof(r.rip) != 128 || unsafe.Offsetof(r.fsBase) != 152 ||
		unsafe.Offsetof(r.mxcsr) != 284 || unsafe.Offsetof(r.zmm) != 448 || unsafe.Offsetof(r.k) != 2496 || unsafe.Offsetof(r.interruptShadow) != 2560 {
		t.Fatal("Go register frame differs from the Linux CPU ABI")
	}
}

func TestCrossPageRestart(t *testing.T) {
	c, m, r := testCPU(t)
	// A mov at the end of an executable page, writing across two data pages.
	copy(m.page[0][4094:], []byte{0x48, 0x89})
	m.page[1][0] = 0x07 // mov [rdi],rax
	m.access[1] = 1
	r.rip, r.gpr[7], r.gpr[0] = 4094, 3*4096-4, 0x8877665544332211
	check := func(addr uint64, access uint32) {
		t.Helper()
		if got := run(c, 1); got != fault || r.rip != 4094 || le.Uint64(c.ram[32:]) != 0 || le.Uint64(c.ram[48:]) != addr || le.Uint32(c.ram[44:]) != access {
			t.Fatalf("event %d rip %#x address %#x access %d", got, r.rip, le.Uint64(c.ram[48:]), le.Uint32(c.ram[44:]))
		}
	}
	check(4096, 2)
	m.access[1] = 5
	check(3*4096, 1)
	if !bytes.Equal(m.page[2][4092:], []byte{0, 0, 0, 0}) {
		t.Fatal("faulting store modified its first page")
	}
	m.access[3] = 3
	if got := run(c, 1); got != EvBudget || r.rip != 4097 || le.Uint64(c.ram[32:]) != 1 || le.Uint32(m.page[2][4092:]) != 0x44332211 || le.Uint32(m.page[3][:]) != 0x88776655 {
		t.Fatal("restarted store")
	}
}

func TestSyscallFaultAndInterruptEvents(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    []byte
		event   uint64
		retired uint64
	}{
		{"syscall", []byte{0x0f, 0x05}, syscall, 1},
		{"undefined", []byte{0x0f, 0x0b}, illegal, 0},
		{"privileged register", []byte{0x0f, 0x20, 0xc0}, gpf, 0},
		{"divide by zero", []byte{0x48, 0xf7, 0xf1}, fpe, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, m, r := testCPU(t)
			copy(m.page[0][:], tc.code)
			le.PutUint64(c.ram[16:], 64)
			le.PutUint32(c.ram[64:], 1)
			if run(c, 2) != interrupt || r.rip != 0 {
				t.Fatal("pending IRQ")
			}
			le.PutUint32(c.ram[64:], 0)
			if ev := run(c, 2); ev != tc.event || le.Uint64(c.ram[32:]) != tc.retired || le.Uint64(c.ram[24:]) != 2-tc.retired || r.rip != tc.retired*uint64(len(tc.code)) {
				t.Fatalf("event=%d rip=%#x retired=%d", ev, r.rip, le.Uint64(c.ram[32:]))
			}
			if tc.event == syscall && (r.gpr[1] != 2 || r.gpr[11] != 0x202) {
				t.Fatal("SYSCALL clobbers")
			}
		})
	}
}

func TestNativeBlockRevalidation(t *testing.T) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("no translator")
	}
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil {
		t.Skip("executable memory unavailable")
	}
	// add rax,1; adc rcx,0; sub rdx,rcx; then hlt, which is the kernel's.
	code := []byte{0x48, 0x83, 0xc0, 1, 0x48, 0x83, 0xd1, 0, 0x48, 0x29, 0xca, 0xf4}
	copy(m.page[0][:], code)
	for range 4 {
		r.rip, r.gpr[0], r.gpr[1], r.gpr[2] = 0, ^uint64(0), 0, 7
		if run(c, 1000) != gpf || r.rip != 11 || r.gpr[0] != 0 || r.gpr[1] != 1 || r.gpr[2] != 6 || le.Uint64(c.ram[24:]) != 997 {
			t.Fatalf("carry across block: rip %#x rax %#x rcx %#x rdx %#x left %d", r.rip, r.gpr[0], r.gpr[1], r.gpr[2], le.Uint64(c.ram[24:]))
		}
	}
	if c.NativeInstructions == 0 {
		t.Fatal("the translator did not execute a block")
	}
	// The kernel says so when it changes code or what a page allows.
	m.page[0][7] = 2
	c.Flush(0, 4096)
	r.rip, r.gpr[0], r.gpr[1], r.gpr[2] = 0, ^uint64(0), 0, 7
	if run(c, 1000) != gpf || r.gpr[1] != 3 || r.gpr[2] != 4 {
		t.Fatal("modified block ran stale instructions")
	}
	m.access[0] = 1
	c.Flush(0, 4096)
	r.rip = 0
	if run(c, 1000) != fault || le.Uint32(c.ram[44:]) != 2 {
		t.Fatal("native block survived execute permission removal")
	}
}

func TestFeatureMask(t *testing.T) {
	// Check discovery and execution independently with every other feature
	// enabled. This catches one feature accidentally enabling another.
	tests := []struct {
		name     string
		feature  uint64
		leaf     uint64
		reg      int
		cpuidBit uint64
		code     []byte
	}{
		{"sse3", IsaSSE3, 1, 1, 1, []byte{0xf3, 0x0f, 0x12, 0xc1}},
		{"ssse3", IsaSSSE3, 1, 1, 1 << 9, []byte{0x66, 0x0f, 0x38, 0x00, 0xc1}},
		{"cx16", IsaCX16, 1, 1, 1 << 13, []byte{0x48, 0x0f, 0xc7, 0x0f}},
		{"sse4.1", IsaSSE41, 1, 1, 1 << 19, []byte{0x66, 0x0f, 0x38, 0x17, 0xc1}},
		{"sse4.1-pextrw", IsaSSE41, 1, 1, 1 << 19, []byte{0x66, 0x0f, 0x3a, 0x15, 0x07, 1}},
		{"sse4.2", IsaSSE42, 1, 1, 1 << 20, []byte{0xf2, 0x0f, 0x38, 0xf1, 0xc1}},
		{"popcnt", IsaPOPCNT, 1, 1, 1 << 23, []byte{0xf3, 0x0f, 0xb8, 0xc1}},
		{"lahf", IsaLAHF, 0x80000001, 1, 1, []byte{0x9f}},
		{"movbe", IsaMOVBE, 1, 1, 1 << 22, []byte{0x0f, 0x38, 0xf0, 0x07}},
		{"bmi1", IsaBMI1, 7, 3, 1 << 3, []byte{0xc4, 0xe2, 0x70, 0xf2, 0xc0}},
		{"bmi2", IsaBMI2, 7, 3, 1 << 8, []byte{0xc4, 0xe2, 0xf3, 0xf5, 0xc0}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, m, r := testCPU(t)
			for _, enabled := range []bool{false, true} {
				r.rip, r.gpr[0], r.gpr[1], r.gpr[7] = 0, tc.leaf, 0, 8192
				request := ^uint64(0)
				if !enabled {
					request &^= tc.feature
				}
				if got := c.SetISA(request); got != request&SupportedISA {
					t.Fatalf("mask %#x", got)
				}
				copy(m.page[0][:], []byte{0x0f, 0xa2})
				if run(c, 1) != EvBudget || (r.gpr[tc.reg]&tc.cpuidBit != 0) != enabled {
					t.Fatalf("enabled=%v leaf %#x registers %x", enabled, tc.leaf, r.gpr[:4])
				}
				copy(m.page[0][2:], tc.code)
				want := uint64(illegal)
				if enabled {
					want = EvBudget
				}
				if got := run(c, 1); got != want {
					t.Fatalf("enabled=%v event=%d want=%d", enabled, got, want)
				}
			}
		})
	}
}

func TestCountCompatibility(t *testing.T) {
	for _, tc := range []struct {
		op              byte
		bit             uint64
		baseline, count uint64
	}{{0xbc, IsaBMI1, 4, 4}, {0xbd, IsaLZCNT, 4, 59}} {
		c, m, r := testCPU(t)
		copy(m.page[0][:], []byte{0xf3, 0x48, 0x0f, tc.op, 0xc1})
		for _, enabled := range []bool{false, true} {
			c.SetISA(0)
			want := tc.baseline
			if enabled {
				c.SetISA(tc.bit)
				want = tc.count
			}
			r.rip, r.gpr[1], r.flags = 0, 16, 0x203
			if run(c, 1) != EvBudget || r.gpr[0] != want || enabled && r.flags&(CF|ZF) != 0 {
				t.Fatalf("op=%x enabled=%v result=%d flags=%x", tc.op, enabled, r.gpr[0], r.flags)
			}
			if enabled {
				r.rip, r.gpr[1] = 0, 0
				if run(c, 1) != EvBudget || r.gpr[0] != 64 || r.flags&(CF|ZF) != CF {
					t.Fatal("zero count")
				}
			}
		}
	}
}

func TestCX16FaultAndRestart(t *testing.T) {
	c, m, r := testCPU(t)
	copy(m.page[0][:], []byte{0xf0, 0x48, 0x0f, 0xc7, 0x0f})
	r.gpr[7], r.gpr[0], r.gpr[2], r.flags = 3*4096+1, 1, 2, 0x242
	le.PutUint64(m.page[3][:], 10)
	le.PutUint64(m.page[3][8:], 11)
	if run(c, 1) != gpf || r.rip != 0 {
		t.Fatal("unaligned CMPXCHG16B")
	}
	r.gpr[7]--
	if run(c, 1) != fault || c.access != 1 || r.rip != 0 || r.gpr[0] != 1 || r.gpr[2] != 2 || r.flags != 0x242 {
		t.Fatal("read-only failed compare must raise a write fault before changing state")
	}
	m.access[3] = 3
	if run(c, 1) != EvBudget || r.flags&ZF != 0 || r.gpr[0] != 10 || r.gpr[2] != 11 {
		t.Fatal("failed compare after restart")
	}
	r.rip, r.gpr[3], r.gpr[1] = 0, 12, 13
	if run(c, 1) != EvBudget || r.flags&ZF == 0 || le.Uint64(m.page[3][:]) != 12 || le.Uint64(m.page[3][8:]) != 13 {
		t.Fatal("successful compare")
	}
}

func TestV2MemoryWidths(t *testing.T) {
	c, m, r := testCPU(t)
	// PMOVZXBQ reads just two bytes. The following page is inaccessible.
	copy(m.page[0][:], []byte{0x66, 0x0f, 0x38, 0x32, 0x07})
	r.gpr[7] = 3*4096 - 2
	m.access[3] = 0
	m.page[2][4094], m.page[2][4095] = 5, 0xfc
	if run(c, 1) != EvBudget || le.Uint64(r.zmm[0][:]) != 5 || le.Uint64(r.zmm[0][8:]) != 0xfc {
		t.Fatal("PMOVZXBQ source width")
	}
	r.rip, r.gpr[7] = 0, 3*4096-1
	before := r.zmm[0]
	if run(c, 1) != fault || c.addr != 3*4096 || r.zmm[0] != before {
		t.Fatal("fault changed destination")
	}
}

func TestLegacySIMDAlignment(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  []byte
		event uint64
	}{
		{"PADDB", []byte{0x66, 0x0f, 0xfc, 0x07}, gpf},
		{"MOVNTDQ", []byte{0x66, 0x0f, 0xe7, 0x07}, gpf},
		{"PSHUFD", []byte{0x66, 0x0f, 0x70, 0x07, 0x1b}, gpf},
		{"MOVDQU", []byte{0xf3, 0x0f, 0x6f, 0x07}, EvBudget},
		{"HADDPS", []byte{0xf2, 0x0f, 0x7c, 0x07}, gpf},
		{"PSHUFB", []byte{0x66, 0x0f, 0x38, 0x00, 0x07}, gpf},
		{"PTEST", []byte{0x66, 0x0f, 0x38, 0x17, 0x07}, gpf},
		{"LDDQU", []byte{0xf2, 0x0f, 0xf0, 0x07}, EvBudget},
		{"PCMPISTRI", []byte{0x66, 0x0f, 0x3a, 0x63, 0x07, 0x08}, EvBudget},
	} {
		c, m, r := testCPU(t)
		copy(m.page[0][:], tc.code)
		r.gpr[7] = 8193
		if got := run(c, 1); got != tc.event {
			t.Errorf("%s event=%d, want %d", tc.name, got, tc.event)
		}
	}
}

func TestMMXAtPageEnd(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  []byte
		width int
		want  [8]byte
	}{
		{"punpcklbw", []byte{0x0f, 0x60, 0x07}, 4, [8]byte{0, 16, 1, 17, 2, 18, 3, 19}},
		{"punpckhbw", []byte{0x0f, 0x68, 0x07}, 8, [8]byte{4, 20, 5, 21, 6, 22, 7, 23}},
		{"paddb", []byte{0x0f, 0xfc, 0x07}, 8, [8]byte{16, 18, 20, 22, 24, 26, 28, 30}},
		{"pshufw", []byte{0x0f, 0x70, 0x07, 0x1b}, 8, [8]byte{22, 23, 20, 21, 18, 19, 16, 17}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, m, r := testCPU(t)
			copy(m.page[0][:], tc.code)
			m.access[3] = 0
			r.gpr[7] = 3*4096 - uint64(tc.width)
			for i := range 8 {
				r.st[0][i] = byte(i)
			}
			for i := range tc.width {
				m.page[2][4096-tc.width+i] = byte(16 + i)
			}
			if ev := run(c, 1); ev != EvBudget || [8]byte(r.st[0][:8]) != tc.want {
				t.Fatalf("event %d, mm0 %x, want %x", ev, r.st[0][:8], tc.want)
			}
			r.rip, r.gpr[7] = 0, r.gpr[7]+1
			before := *r
			if ev := run(c, 1); ev != fault || c.addr != 3*4096 || *r != before {
				t.Fatalf("faulting read: event %d, address %#x, mm0 %x", ev, c.addr, r.st[0][:8])
			}
		})
	}
}

func TestWordStackOperations(t *testing.T) {
	c, m, r := testCPU(t)
	copy(m.page[0][:], []byte{0x66, 0xc9, 0x66, 0x9d, 0x0f, 0xa1}) // leavew; popfw; pop fs
	m.access[3] = 0
	r.gpr[5] = 3*4096 - 2
	le.PutUint16(m.page[2][4094:], 0x1234)
	if ev := run(c, 1); ev != EvBudget || r.gpr[4] != 3*4096 || r.gpr[5] != 0x1234 {
		t.Fatalf("leavew: event %d, rsp %#x, rbp %#x", ev, r.gpr[4], r.gpr[5])
	}
	const preserved = 1<<21 | 1<<18 | 1<<9
	r.flags = preserved | DF | 2
	r.gpr[4] = 2 * 4096
	le.PutUint16(m.page[2][:], uint16(CF))
	if ev := run(c, 1); ev != EvBudget || r.gpr[4] != 2*4096+2 || r.flags != preserved|CF|2 {
		t.Fatalf("popfw: event %d, rsp %#x, flags %#x", ev, r.gpr[4], r.flags)
	}
	le.PutUint64(m.page[2][2:], 7) // selector outside the GDT
	sp := r.gpr[4]
	if ev := run(c, 1); ev != gpf || r.rip != 4 || r.gpr[4] != sp || r.fs != 0 {
		t.Fatalf("faulting pop fs: event %d, rip %#x, rsp %#x", ev, r.rip, r.gpr[4])
	}
	le.PutUint64(m.page[2][2:], 0x2b)
	if ev := run(c, 1); ev != EvBudget || r.gpr[4] != sp+8 || r.fs != 0x2b {
		t.Fatalf("pop fs: event %d, rsp %#x, fs %#x", ev, r.gpr[4], r.fs)
	}
}

func TestRoundUnmaskedException(t *testing.T) {
	c, m, r := testCPU(t)
	copy(m.page[0][:], []byte{0x66, 0x0f, 0x3a, 0x0a, 0xc1, 0x00}) // roundss xmm0,xmm1,nearest
	r.mxcsr &^= 1 << 12
	le.PutUint32(r.zmm[1][:], 0x3fc00000)
	before := r.zmm[0]
	if run(c, 1) != fpe || c.detail != 19<<32|6 || r.rip != 0 || r.zmm[0] != before || r.mxcsr&(1<<5) == 0 {
		t.Fatal("unmasked precision exception must preserve the destination")
	}
	r.mxcsr |= 1 << 12
	if run(c, 1) != EvBudget || le.Uint32(r.zmm[0][:]) != 0x40000000 {
		t.Fatal("restart after masking precision")
	}
}

func TestReciprocal(t *testing.T) {
	for _, tc := range []struct{ in, rc, rs uint32 }{
		{0, 0x7f800000, 0x7f800000}, {0x80000000, 0xff800000, 0xff800000},
		{1, 0x7f800000, 0x7f800000}, {0x7f800000, 0, 0},
		{0xff800000, 0x80000000, 0xffc00000}, {0x7f800001, 0x7fc00001, 0x7fc00001},
		{0x40800000, 0x3e800000, 0x3f000000}, {0xc0800000, 0xbe800000, 0xffc00000},
	} {
		if reciprocal(tc.in, false) != tc.rc || reciprocal(tc.in, true) != tc.rs {
			t.Errorf("input %#x", tc.in)
		}
	}
}

// TestUnimplementedVectorState: without what x86-64-v3 adds, as with
// ROOMETTE_X64_LEVEL=v2, CPUID offers none of it and its instructions are
// invalid.
func TestUnimplementedVectorState(t *testing.T) {
	saved := SupportedISA
	SupportedISA = baseISA
	t.Cleanup(func() { SupportedISA = saved })
	c, m, r := testCPU(t)
	copy(m.page[0][:], []byte{0x0f, 0xa2})
	for _, tc := range []struct {
		leaf     uint64
		reg      int
		reserved uint64
	}{
		{1, 1, 1<<12 | 1<<26 | 1<<27 | 1<<28 | 1<<29},        // FMA, XSAVE, OSXSAVE, AVX, F16C
		{7, 3, 1<<5 | 1<<16 | 1<<17 | 1<<28 | 1<<30 | 1<<31}, // AVX2 and v4's AVX-512 subsets
	} {
		r.rip, r.gpr[0], r.gpr[1] = 0, tc.leaf, 0
		if run(c, 1) != EvBudget || r.gpr[tc.reg]&tc.reserved != 0 {
			t.Fatalf("unsupported vector state advertised in leaf %d", tc.leaf)
		}
	}
	for _, code := range [][]byte{{0x0f, 0x01, 0xd0}, {0xc5, 0xf8, 0x77}} { // XGETBV and VZEROUPPER
		r.rip = 0
		copy(m.page[0][:], code)
		if run(c, 1) != illegal || r.rip != 0 {
			t.Fatalf("unsupported instruction %x", code)
		}
	}
}

func TestPackedStringLengthWidth(t *testing.T) {
	for _, test := range []struct {
		code  []byte
		index uint64
	}{
		{[]byte{0x66, 0x0f, 0x3a, 0x61, 0xc1, 0}, 16},
		{[]byte{0x66, 0x48, 0x0f, 0x3a, 0x61, 0xc1, 0}, 0},
	} {
		c, m, r := testCPU(t)
		copy(m.page[0][:], test.code)
		r.gpr[0], r.gpr[2] = 1<<32, 16
		r.zmm[0][0], r.zmm[1][0] = 'a', 'a'
		if run(c, 1) != EvBudget || r.gpr[1] != test.index {
			t.Fatalf("PCMPESTRI %x index %d, want %d", test.code, r.gpr[1], test.index)
		}
	}
}

// x86asm reads past the end of some VEX instructions that are cut short.
// The bytes before the end of a page may be any, also of an instruction
// that the next page has the rest of.
func TestTruncatedVEX(t *testing.T) {
	// rorx r8, [r10+0x11], 0x11, and what a page can have of it.
	full := []byte{0xc4, 0x43, 0xfb, 0xf0, 0x42, 0x11, 0x11}
	for n := 1; n < len(full); n++ {
		if inst, err := Decode(full[:n]); err == nil && inst.Len > n {
			t.Fatalf("%d bytes decoded as %d", n, inst.Len)
		}
	}
	c, m, r := testCPU(t)
	m.access[1] = 5
	for split := 1; split < len(full); split++ {
		at := 4096 - split
		m.page[0], m.page[1] = [4096]byte{}, [4096]byte{}
		copy(m.page[0][at:], full[:split])
		copy(m.page[1][:], full[split:])
		m.page[1][len(full)-split] = 0xf4
		le.PutUint64(m.page[2][0x11:], 0x1122334455667788)
		r.rip, r.gpr[10], r.gpr[8] = uint64(at), 0x2000, 0
		if ev := run(c, 16); ev != gpf || r.gpr[8] != 0x3bc4089119a22ab3 {
			t.Fatalf("split at %d: event %d, r8 %#x", split, ev, r.gpr[8])
		}
	}
}

func TestBMIIgnoredREX(t *testing.T) {
	c, m, r := testCPU(t)
	// blsr rax, fs:[ecx]. The segment prefix cancels the preceding REX.
	code := []byte{0x4f, 0x64, 0x67, 0xc4, 0xe2, 0xf8, 0xf3, 0x09}
	copy(m.page[0][:], code)
	r.fsBase, r.gpr[1] = 0x2000, 0x100000020
	le.PutUint64(m.page[2][0x20:], 13)
	if ev := run(c, 1); ev != EvBudget || r.rip != uint64(len(code)) || r.gpr[0] != 12 {
		t.Fatalf("BLSR: event %d, RIP %#x, RAX %#x", ev, r.rip, r.gpr[0])
	}
}
