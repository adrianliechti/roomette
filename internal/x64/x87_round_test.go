package x64

import (
	"math"
	"testing"
)

// FIST and FISTP round as the control word says, FISTTP toward zero, and
// FRNDINT leaves the rounded value on the stack.
func TestX87Rounding(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value float64
		rc    uint16
		code  []byte
		want  int64
		bytes int
		pops  bool
	}{
		{"fistp nearest", 2.5, 0, []byte{0xdb, 0x1f}, 2, 4, true},
		{"fistp nearest odd", 3.5, 0, []byte{0xdb, 0x1f}, 4, 4, true},
		{"fistp down", -2.25, 1, []byte{0xdb, 0x1f}, -3, 4, true},
		{"fistp up", 2.25, 2, []byte{0xdb, 0x1f}, 3, 4, true},
		{"fistp toward zero", -2.75, 3, []byte{0xdb, 0x1f}, -2, 4, true},
		{"fistp 64 bits", 1e15 + 0.5, 3, []byte{0xdf, 0x3f}, 1e15, 8, true},
		{"fistp 16 bits", -7.5, 0, []byte{0xdf, 0x1f}, -8, 2, true},
		{"fist keeps the stack", 6.5, 0, []byte{0xdb, 0x17}, 6, 4, false},
		{"fisttp", 6.99, 0, []byte{0xdb, 0x0f}, 6, 4, true},
		{"frndint then fistp", -0.5, 2, []byte{0xd9, 0xfc, 0xdb, 0x1f}, 0, 4, true},
		{"frndint down then fistp", 5.75, 1, []byte{0xd9, 0xfc, 0xdb, 0x1f}, 5, 4, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, m, r := testCPU(t)
			// fld qword [rsi]; then the instructions, storing at [rdi].
			copy(m.page[0][:], append([]byte{0xdd, 0x06}, tc.code...))
			le.PutUint64(m.page[2][:], math.Float64bits(tc.value))
			r.gpr[6], r.gpr[7] = 0x2000, 0x2100
			r.fpuCW = 0x37f | tc.rc<<10
			steps := uint64(1 + len(tc.code)/2)
			if got := run(c, steps); got != EvBudget {
				t.Fatalf("event %d at %#x", got, r.rip)
			}
			got := signed(le.Uint64(m.page[2][0x100:]), tc.bytes)
			if got != tc.want {
				t.Fatalf("stored %d, want %d", got, tc.want)
			}
			if empty := r.fpuTW == 0xffff; empty != tc.pops {
				t.Fatalf("tag word %#x after the store", r.fpuTW)
			}
		})
	}
}

// The 80-bit forms of FLD and FSTP move all ten bytes, and FSQRT works on
// what they hold.
func TestX87Extended(t *testing.T) {
	c, m, r := testCPU(t)
	// fld qword [rsi]; fstp tbyte [rdi]; fld tbyte [rdi]; fsqrt; fstp tbyte [rdi+16]; fld tbyte [rdi+16]; fstp qword [rdi+32]
	copy(m.page[0][:], []byte{0xdd, 0x06, 0xdb, 0x3f, 0xdb, 0x2f, 0xd9, 0xfa, 0xdb, 0x7f, 0x10, 0xdb, 0x6f, 0x10, 0xdd, 0x5f, 0x20})
	le.PutUint64(m.page[2][:], math.Float64bits(-6.25))
	for i := range 48 {
		m.page[2][0x100+i] = 0xee
	}
	r.gpr[6], r.gpr[7] = 0x2000, 0x2100
	if got := run(c, 2); got != EvBudget {
		t.Fatalf("event %d at %#x", got, r.rip)
	}
	// -6.25 is -1.5625 * 2^2: the sign and exponent are in the last two bytes.
	if got := m.page[2][0x100:0x10a]; le.Uint64(got) != 0xc800000000000000 || le.Uint16(got[8:]) != 0xc001 {
		t.Fatalf("stored %x", got)
	}
	if m.page[2][0x10a] != 0xee {
		t.Fatal("stored more than ten bytes")
	}
	m.page[2][0x109] &^= 0x80 // 6.25 now
	if got := run(c, 5); got != EvBudget {
		t.Fatalf("event %d at %#x", got, r.rip)
	}
	if got := math.Float64frombits(le.Uint64(m.page[2][0x120:])); got != 2.5 {
		t.Fatalf("square root %v", got)
	}
	if r.fpuTW != 0xffff {
		t.Fatalf("tag word %#x", r.fpuTW)
	}
}

// FIADD, FISUB, FISUBR, FIMUL, FIDIV and FIDIVR take an integer of 32 or 16
// bits from memory, and FICOMP compares with one. Dividing by zero with the
// exception masked gives an infinity, which FISTP stores as the integer
// indefinite.
func TestX87IntegerOperands(t *testing.T) {
	const indefinite = math.MinInt32
	fild, fistp := []byte{0xdb, 0x06}, []byte{0xdb, 0x1f} // fild dword [rsi]; fistp dword [rdi]
	for _, tc := range []struct {
		name  string
		value int32
		d     int32 // at [rsi+4]
		w     int16 // at [rsi+8]
		op    []byte
		want  int64
	}{
		{"fiadd", 5, -7, 0, []byte{0xda, 0x46, 0x04}, -2},
		{"fisub", 5, 7, 0, []byte{0xda, 0x66, 0x04}, -2},
		{"fisubr", 5, 12, 0, []byte{0xda, 0x6e, 0x04}, 7},
		{"fimul", -3, 7, 0, []byte{0xda, 0x4e, 0x04}, -21},
		{"fidiv", -21, 7, 0, []byte{0xda, 0x76, 0x04}, -3},
		{"fidivr", 4, -20, 0, []byte{0xda, 0x7e, 0x04}, -5},
		{"fidiv by zero", 1, 0, 0, []byte{0xda, 0x76, 0x04}, indefinite},
		{"fiadd word", 5, 0, -300, []byte{0xde, 0x46, 0x08}, -295},
		{"fisub word", 5, 0, 2, []byte{0xde, 0x66, 0x08}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, m, r := testCPU(t)
			copy(m.page[0][:], append(append(append([]byte{}, fild...), tc.op...), fistp...))
			le.PutUint32(m.page[2][:], uint32(tc.value))
			le.PutUint32(m.page[2][4:], uint32(tc.d))
			le.PutUint16(m.page[2][8:], uint16(tc.w))
			r.gpr[6], r.gpr[7] = 0x2000, 0x2100
			if got := run(c, 3); got != EvBudget {
				t.Fatalf("event %d at %#x", got, r.rip)
			}
			if got := signed(le.Uint64(m.page[2][0x100:]), 4); got != tc.want {
				t.Fatalf("stored %d, want %d", got, tc.want)
			}
		})
	}

	// fild dword [rsi]; ficomp dword [rsi+4]; fnstsw ax: 3 < 5 sets C0 alone.
	c, m, r := testCPU(t)
	copy(m.page[0][:], []byte{0xdb, 0x06, 0xda, 0x5e, 0x04, 0xdf, 0xe0})
	le.PutUint32(m.page[2][:], 3)
	le.PutUint32(m.page[2][4:], 5)
	r.gpr[6] = 0x2000
	if got := run(c, 3); got != EvBudget {
		t.Fatalf("event %d at %#x", got, r.rip)
	}
	if cc := r.gpr[0] & 0x4500; cc != 0x100 {
		t.Fatalf("condition codes %#x after ficomp, want C0", cc)
	}
	if r.fpuTW != 0xffff {
		t.Fatalf("tag word %#x: ficomp did not pop", r.fpuTW)
	}
}
