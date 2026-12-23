package x64

import (
	"fmt"
	"strings"
	"testing"
)

// ymmText is a YMM register as testdata/gatherprobe.c prints it: its four
// quadwords from the highest.
func ymmText(v [64]byte) string {
	var q []string
	for k := 3; k >= 0; k-- {
		q = append(q, fmt.Sprintf("%016x", le.Uint64(v[8*k:])))
	}
	return strings.Join(q, "_")
}

func setYMM(r *registers, n int, q0, q1, q2, q3 uint64) {
	for k, q := range []uint64{q0, q1, q2, q3} {
		le.PutUint64(r.zmm[n][8*k:], q)
	}
}

// A gather or a masked access whose element is in a page that may not be
// accessed so, as an AMD EPYC leaves it (testdata/gatherprobe.c): what the
// gather loaded below the fault stays, with its elements of the mask
// clear and the others as they were; nothing above the elements becomes
// zero yet; a masked store stores nothing and a masked load loads nothing.
func TestGatherFaultsAgainstEPYC(t *testing.T) {
	for _, tc := range []struct {
		name       string
		code       []byte
		rdi        uint64
		dword      bool
		index      [4]uint64
		fault      uint64
		ymm0, ymm1 string
	}{
		{"vpgatherqq ymm", []byte{0xc4, 0xe2, 0xf5, 0x91, 0x04, 0x17}, 0x4fe0, false, [4]uint64{0, 0x10, 0x20, 0x30}, 0x5000,
			"00ffffffffffffff_00ffffffffffffff_f7f6f5f4f3f2f1f0_e7e6e5e4e3e2e1e0",
			"8000000000000000_8000000000000000_0000000000000000_0000000000000000"},
		{"vpgatherqq xmm", []byte{0xc4, 0xe2, 0xf1, 0x91, 0x04, 0x17}, 0x4fe0, false, [4]uint64{0x20, 0x30, 0x40, 0x50}, 0x5000,
			"00ffffffffffffff_00ffffffffffffff_00ffffffffffffff_00ffffffffffffff",
			"8000000000000000_8000000000000000_8000000000000000_8000000000000000"},
		{"vpgatherdd ymm", []byte{0xc4, 0xe2, 0x75, 0x90, 0x04, 0x97}, 0x4fe0, true, [4]uint64{1 << 32, 3<<32 | 2, 9<<32 | 8, 11<<32 | 10}, 0x5000,
			"00ffffff00ffffff_00ffffff00ffffff_efeeedecebeae9e8_e7e6e5e4e3e2e1e0",
			"8000000080000000_8000000080000000_0000000000000000_0000000000000000"},
	} {
		c, m, r := v3CPU(t)
		for i := 0xfe0; i < 0x1000; i++ {
			m.page[4][i] = byte(i)
		}
		copy(m.page[0][:], tc.code)
		r.gpr[7] = tc.rdi
		if tc.dword {
			setYMM(r, 0, 0x00ffffff00ffffff, 0x00ffffff00ffffff, 0x00ffffff00ffffff, 0x00ffffff00ffffff)
			setYMM(r, 1, 0x8000000080000000, 0x8000000080000000, 0x8000000080000000, 0x8000000080000000)
		} else {
			setYMM(r, 0, 0x00ffffffffffffff, 0x00ffffffffffffff, 0x00ffffffffffffff, 0x00ffffffffffffff)
			setYMM(r, 1, 1<<63, 1<<63, 1<<63, 1<<63)
		}
		setYMM(r, 2, tc.index[0], tc.index[1], tc.index[2], tc.index[3])
		if ev := run(c, 1); ev != fault || le.Uint64(c.ram[48:]) != tc.fault || r.rip != 0 {
			t.Fatalf("%s: event %d for %#x", tc.name, ev, le.Uint64(c.ram[48:]))
		}
		if got := ymmText(r.zmm[0]); got != tc.ymm0 {
			t.Errorf("%s: destination %s, the EPYC's %s", tc.name, got, tc.ymm0)
		}
		if got := ymmText(r.zmm[1]); got != tc.ymm1 {
			t.Errorf("%s: mask %s, the EPYC's %s", tc.name, got, tc.ymm1)
		}
	}
	for _, tc := range []struct {
		name  string
		code  []byte
		rdi   uint64
		fault uint64
	}{
		{"vmaskmovps store", []byte{0xc4, 0xe2, 0x65, 0x2e, 0x77, 0x10}, 0x2fe0, 0x300c},
		{"vpmaskmovd store", []byte{0xc4, 0xe2, 0x65, 0x8e, 0x77, 0x10}, 0x2fe0, 0x300c},
		{"vmaskmovps load", []byte{0xc4, 0xe2, 0x65, 0x2c, 0x77, 0x10}, 0x4fe0, 0x500c},
	} {
		c, m, r := v3CPU(t)
		for i := 0xfe0; i < 0x1000; i++ {
			m.page[2][i], m.page[4][i] = byte(i), byte(i)
		}
		copy(m.page[0][:], tc.code)
		r.gpr[7] = tc.rdi
		setYMM(r, 3, 0xffffffff, 0, 0, 0xffffffff<<32)
		setYMM(r, 6, ^uint64(0), ^uint64(0), ^uint64(0), ^uint64(0))
		before := r.zmm[6]
		if ev := run(c, 1); ev != fault || le.Uint64(c.ram[48:]) != tc.fault {
			t.Fatalf("%s: event %d for %#x", tc.name, ev, le.Uint64(c.ram[48:]))
		}
		for i := 0xfe0; i < 0x1000; i++ {
			if m.page[2][i] != byte(i) {
				t.Fatalf("%s: stored at %#x", tc.name, i)
			}
		}
		if r.zmm[6] != before {
			t.Fatalf("%s: loaded %s", tc.name, ymmText(r.zmm[6]))
		}
	}
}

func TestMaskedStoreSplitElement(t *testing.T) {
	c, m, r := v3CPU(t)
	// vpmaskmovd [rdi], ymm3, ymm6. The second enabled dword crosses
	// into a read-only page. Both dwords must be restartable.
	copy(m.page[0][:], []byte{0xc4, 0xe2, 0x65, 0x8e, 0x37})
	r.gpr[7] = 0x2ffb
	setYMM(r, 3, 0x8000000080000000, 0, 0, 0)
	setYMM(r, 6, 0x8877665544332211, 0, 0, 0)
	if ev := run(c, 1); ev != fault || c.addr != 0x3000 || c.access != 1 || r.rip != 0 {
		t.Fatalf("event %d, address %#x, access %d, RIP %#x", ev, c.addr, c.access, r.rip)
	}
	if le.Uint64(m.page[2][0xff8:]) != 0 {
		t.Fatal("faulting masked store changed the first page")
	}
	m.access[3] = 3
	if ev := run(c, 1); ev != EvBudget || le.Uint64(m.page[2][0xff8:]) != 0x5544332211000000 || le.Uint32(m.page[3][:]) != 0x00887766 {
		t.Fatalf("restarted store: event %d, bytes %x %x", ev, m.page[2][0xff8:], m.page[3][:4])
	}
}

func TestMaskMovDQUFaultAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name string
		code []byte
	}{
		{"sse2", []byte{0x66, 0x0f, 0xf7, 0xca}},
		{"avx", []byte{0xc5, 0xf9, 0xf7, 0xca}},
	} {
		for _, how := range []string{"interpreted", "exact", "fast"} {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				native := how != "interpreted"
				exactFlags(t, how != "fast")
				c, m, r := v3CPU(t)
				if native {
					c.EnableNative()
				}
				// ADD sets CF, PF, AF and ZF. A fault at the implicit store
				// must expose them even though the following XOR replaces them,
				// unless ExactFlags is off.
				code := append([]byte{0x83, 0xc0, 1, 0x64, 0x67}, tc.code...) // add eax,1; addr32 fs:(v)maskmovdqu xmm1,xmm2
				copy(m.page[0][:], append(code, 0x31, 0xc9, 0xf4))
				r.gpr[0], r.gpr[7], r.fsBase = 0xffffffff, 1<<40|0xff8, 0x2000
				for j := range 16 {
					r.zmm[1][j], r.zmm[2][j] = byte(j+1), 0x7f
				}
				for _, j := range []int{2, 7, 10, 15} {
					r.zmm[2][j] = 0x80
				}
				wantFlags := uint64(0x202 | CF | PF | AF | ZF)
				ev, ignored := run(c, 128), uint64(0)
				if how == "fast" {
					ignored = ArithmeticFlags
				}
				if ev != fault || c.addr != 0x3002 || c.access != 1 || r.rip != 3 || (r.flags^wantFlags)&^ignored != 0 {
					t.Fatalf("event %d at %#x, access %d, RIP %#x, flags %#x (want %#x)", ev, c.addr, c.access, r.rip, r.flags, wantFlags)
				}
				if le.Uint64(m.page[2][0xff8:]) != 0 {
					t.Fatal("faulting store changed the first page")
				}
				m.access[3] = 3
				if ev := run(c, 128); ev != gpf || r.rip != uint64(len(code)+2) || le.Uint64(m.page[2][0xff8:]) != 0x0800000000030000 || le.Uint64(m.page[3][:]) != 0x10000000000b0000 {
					t.Fatalf("restarted store: event %d, RIP %#x, bytes %x %x", ev, r.rip, m.page[2][0xff8:], m.page[3][:8])
				}
			})
		}
	}
}

func TestMaskMovDQUWithoutAVX(t *testing.T) {
	c, m, r := testCPU(t)
	c.SetISA(baseISA)
	copy(m.page[0][:], []byte{0x66, 0x0f, 0xf7, 0xca, 0xc5, 0xf9, 0xf7, 0xca}) // legacy then VEX, xmm1,xmm2
	r.gpr[7] = 0x2ff8
	m.access[2], m.access[3] = 0, 3
	r.zmm[1][9], r.zmm[2][9] = 0xa9, 0xff // only the second page is touched
	if ev := run(c, 2); ev != illegal || r.rip != 4 || m.page[3][1] != 0xa9 {
		t.Fatalf("event %d, RIP %#x, stored %#x", ev, r.rip, m.page[3][1])
	}
}

func TestVPMOVMSKBByteOrder(t *testing.T) {
	c, m, r := v3CPU(t)
	c.EnableNative()
	copy(m.page[0][:], []byte{0xc5, 0xfd, 0xd7, 0xc1, 0xf4}) // vpmovmskb eax, ymm1; hlt
	for i := range 32 {
		r.zmm[1][i] = 0x7f
	}
	for _, tc := range []struct{ limit, event uint64 }{{1, EvBudget}, {128, gpf}} {
		for i := range 32 {
			r.rip, r.gpr[0], r.zmm[1][i] = 0, ^uint64(0), 0x80
			if ev := run(c, tc.limit); ev != tc.event || r.rip != 4 || r.gpr[0] != uint64(1)<<i {
				t.Fatalf("budget %d, lane %d: event %d, RIP %#x, mask %#x", tc.limit, i, ev, r.rip, r.gpr[0])
			}
			r.zmm[1][i] = 0x7f
		}
	}
}

// A gather that completes clears its mask and what is above its
// elements in the destination; elements whose mask is clear keep their
// value, and an address of 32 bits wraps.
func TestGatherCompletes(t *testing.T) {
	c, m, r := v3CPU(t)
	for i := range 4096 {
		m.page[2][i] = byte(i * 7)
	}
	// vpgatherqd xmm0, [rdi+ymm2*4+0x10], xmm1; addr32 vpgatherdd xmm3, [edi+xmm2*1], xmm4
	copy(m.page[0][:], []byte{0xc4, 0xe2, 0x75, 0x91, 0x44, 0x97, 0x10, 0x67, 0xc4, 0xe2, 0x59, 0x90, 0x1c, 0x17})
	r.gpr[7] = 0x2000
	setYMM(r, 0, 0x1111111111111111, 0x2222222222222222, 0x3333333333333333, 0x4444444444444444)
	setYMM(r, 1, 0x00000000_80000000, 0x80000000_00000000, 7, 7)
	setYMM(r, 2, 0, 1, 2, 0xffffffffffffffff)
	if run(c, 1) != EvBudget {
		t.Fatal("vpgatherqd")
	}
	// The first and the last element, the last from index -1.
	want := [64]byte{}
	copy(want[0:], m.page[2][0x10:0x14])
	le.PutUint32(want[4:], 0x11111111)
	le.PutUint32(want[8:], 0x22222222)
	copy(want[12:], m.page[2][0x0c:0x10])
	if r.zmm[0] != want || r.zmm[1] != [64]byte{} {
		t.Fatalf("vpgatherqd: %s mask %s", ymmText(r.zmm[0]), ymmText(r.zmm[1]))
	}
	r.gpr[7] = 0x1_0000_2000
	setYMM(r, 2, 0x10, 0, 0, 0)
	setYMM(r, 4, ^uint64(0), ^uint64(0), 0, 0)
	if run(c, 1) != EvBudget || le.Uint32(r.zmm[3][:]) != le.Uint32(m.page[2][0x10:]) || le.Uint32(r.zmm[3][4:]) != le.Uint32(m.page[2][:]) {
		t.Fatalf("addr32 vpgatherdd: %s", ymmText(r.zmm[3]))
	}
}
