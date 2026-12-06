package x64

import (
	"math"
	"math/big"
	"testing"
)

// CVTSI2SS and ADDSD round as MXCSR says, on both paths.
func TestRoundingMode(t *testing.T) {
	code := []byte{
		0xf3, 0x48, 0x0f, 0x2a, 0xc0, // cvtsi2ss xmm0,rax
		0x66, 0x0f, 0x7e, 0xc1, // movd ecx,xmm0
		0xf3, 0x0f, 0x58, 0xc0, // addss xmm0,xmm0  (exact)
		0xf2, 0x0f, 0x58, 0xca, // addsd xmm1,xmm2
		0x66, 0x48, 0x0f, 0x7e, 0xca, // movq rdx,xmm1
		0xf4,
	}
	var got [2][2]uint64
	for native := range 2 {
		c, m, r := testCPU(t)
		if native == 1 {
			c.EnableNative()
		}
		copy(m.page[0][:], code)
		r.rip, r.gpr[0] = 0, 16777219
		r.mxcsr = 0x3f80 // down
		le.PutUint64(r.zmm[1][:], math.Float64bits(1))
		le.PutUint64(r.zmm[2][:], math.Float64bits(-0x1p-60))
		if ev := run(c, 128); ev != gpf {
			t.Fatalf("native %d: event %d at %#x", native, ev, r.rip)
		}
		got[native] = [2]uint64{r.gpr[1], r.gpr[2]}
	}
	want := [2]uint64{uint64(math.Float32bits(16777218)), math.Float64bits(1 - 0x1p-53)}
	for native := range 2 {
		if got[native] != want {
			t.Errorf("native %d: rounding down gives %#x, want %#x", native, got[native], want)
		}
	}
}

// interpret runs code and then HLT on the interpreter alone, with MXCSR as
// given and the registers that set gives, and returns the registers.
func interpret(t *testing.T, code []byte, mxcsr uint32, set func(r *registers)) registers {
	t.Helper()
	c, m, r := bareCPU()
	defer c.Close()
	copy(m.page[0][:], code)
	m.page[0][len(code)] = 0xf4
	r.rip, r.mxcsr, r.gpr[2] = 0, mxcsr, 0x2000
	set(r)
	if ev := run(c, 16); ev != gpf {
		t.Fatalf("% x: event %d at %#x", code, ev, r.rip)
	}
	return *r
}

// ieee is x as a number of n bytes, rounded as mode says with the denormals
// and the overflow of IEEE 754. x is exact, or rounded the same way to far
// more bits, which rounds alike.
func ieee(x *big.Float, n int, mode big.RoundingMode) float64 {
	prec, least, most := uint(53), 0x1p-1022, math.MaxFloat64
	if n == 4 {
		prec, least, most = 24, 0x1p-126, math.MaxFloat32
	}
	if x.IsInf() || x.Sign() == 0 {
		f, _ := x.Float64()
		return f
	}
	z := new(big.Float).SetMode(mode)
	if new(big.Float).Abs(x).Cmp(big.NewFloat(least)) < 0 {
		// A denormal has the bits down to the least one: those that x
		// plus twice the least normal number has at one more bit.
		bias := big.NewFloat(math.Copysign(2*least, float64(x.Sign())))
		z.SetPrec(prec+1).Add(x, bias)
		f, _ := z.Sub(z, bias).Float64()
		// A result that rounds to zero keeps the sign of x.
		return math.Copysign(f, float64(x.Sign()))
	}
	f, _ := z.SetPrec(prec).Set(x).Float64()
	if math.Abs(f) > most {
		if mode == big.ToZero || mode == big.ToNegativeInf && x.Sign() > 0 || mode == big.ToPositiveInf && x.Sign() < 0 {
			return math.Copysign(most, f)
		}
		return math.Inf(x.Sign())
	}
	return f
}

// exactly is what op gives from a and b, or i, as a big.Float of 4096 bits
// rounded as mode says if it has to be.
func exactly(op string, a, b float64, i int64, mode big.RoundingMode) *big.Float {
	z := new(big.Float).SetPrec(4096).SetMode(mode)
	l, r := new(big.Float).SetFloat64(a), new(big.Float).SetFloat64(b)
	switch op {
	case "add":
		z.Add(l, r)
	case "sub":
		z.Sub(l, r)
	case "mul":
		z.Mul(l, r)
	case "div":
		z.Quo(l, r)
	case "sqrt":
		// big's root is not quite rounded as it says: one that is exact
		// is a float64 here.
		z.Sqrt(r)
		s, _ := z.Float64()
		square := new(big.Float).SetPrec(256).SetFloat64(s)
		if square.Mul(square, square).Cmp(r) == 0 {
			z.SetFloat64(s)
		}
	case "cvtsi":
		z.SetInt64(i)
	case "cvtsd2ss":
		z.Set(r)
	}
	return z
}

// Each operation of SSE, rounded each way on the interpreter, as math/big
// rounds its exact result.
func TestDirectedRounding(t *testing.T) {
	// Instructions on xmm0 and xmm1, or xmm0 and rax: for float32s and for
	// float64s, one of them and all of them.
	scalar := map[string][2][]byte{
		"add":      {{0xf3, 0x0f, 0x58, 0xc1}, {0xf2, 0x0f, 0x58, 0xc1}},
		"sub":      {{0xf3, 0x0f, 0x5c, 0xc1}, {0xf2, 0x0f, 0x5c, 0xc1}},
		"mul":      {{0xf3, 0x0f, 0x59, 0xc1}, {0xf2, 0x0f, 0x59, 0xc1}},
		"div":      {{0xf3, 0x0f, 0x5e, 0xc1}, {0xf2, 0x0f, 0x5e, 0xc1}},
		"sqrt":     {{0xf3, 0x0f, 0x51, 0xc1}, {0xf2, 0x0f, 0x51, 0xc1}},
		"cvtsi":    {{0xf3, 0x48, 0x0f, 0x2a, 0xc0}, {0xf2, 0x48, 0x0f, 0x2a, 0xc0}},
		"cvtsd2ss": {{0xf2, 0x0f, 0x5a, 0xc1}, nil},
	}
	packed := map[string][2][]byte{
		"add":      {{0x0f, 0x58, 0xc1}, {0x66, 0x0f, 0x58, 0xc1}},
		"sub":      {{0x0f, 0x5c, 0xc1}, {0x66, 0x0f, 0x5c, 0xc1}},
		"mul":      {{0x0f, 0x59, 0xc1}, {0x66, 0x0f, 0x59, 0xc1}},
		"div":      {{0x0f, 0x5e, 0xc1}, {0x66, 0x0f, 0x5e, 0xc1}},
		"sqrt":     {{0x0f, 0x51, 0xc1}, {0x66, 0x0f, 0x51, 0xc1}},
		"cvtsi":    {{0x0f, 0x5b, 0xc1}, nil},       // cvtdq2ps, of int32s
		"cvtsd2ss": {{0x66, 0x0f, 0x5a, 0xc1}, nil}, // cvtpd2ps
	}
	const max64, max32 = math.MaxFloat64, math.MaxFloat32
	for _, tc := range []struct {
		op   string
		n    int // bytes of the result
		a, b float64
		i    int64
	}{
		{op: "add", n: 8, a: 1, b: 0x1p-60},
		{op: "add", n: 8, a: -1, b: -0x1p-60},
		{op: "add", n: 8, a: 0x1p-60, b: 1},
		{op: "add", n: 8, a: 1, b: -0x1p-80},
		{op: "add", n: 8, a: 0x1.0000000000001p0, b: 0x1p-53},
		{op: "add", n: 8, a: max64, b: max64},
		{op: "add", n: 8, a: max64, b: 0x1p970},
		{op: "add", n: 8, a: -max64, b: -0x1p970},
		{op: "add", n: 8, a: 0x1p-1022, b: -0x1p-1074},
		{op: "sub", n: 8, a: 1, b: 0x1p-60},
		{op: "sub", n: 8, a: -1, b: 0x1p-60},
		{op: "sub", n: 8, a: 0x1p-1022, b: 0x1.0000000000001p-1022},
		{op: "sub", n: 8, a: max64, b: -max64},
		{op: "mul", n: 8, a: 0x1.0000000000001p0, b: 0x1.0000000000001p0},
		{op: "mul", n: 8, a: -0x1.0000000000001p0, b: 0x1.0000000000001p0},
		{op: "mul", n: 8, a: 0x1p-600, b: 0x1p-500},
		{op: "mul", n: 8, a: -0x1p-600, b: 0x1p-500},
		{op: "mul", n: 8, a: 1e-200, b: 1e-200},
		{op: "mul", n: 8, a: 0x1.0000000000001p-537, b: 0x1.8p-537},
		{op: "mul", n: 8, a: 3, b: 0x1.5555555555555p-1024},
		{op: "mul", n: 8, a: 0x1.fffffffffffffp-1, b: 0x1p-1022},
		{op: "mul", n: 8, a: -0x1.fffffffffffffp-1, b: 0x1.0000000000001p-1022},
		{op: "mul", n: 8, a: max64, b: 2},
		{op: "mul", n: 8, a: max64, b: -1.5},
		{op: "div", n: 8, a: 1, b: 3},
		{op: "div", n: 8, a: -1, b: 3},
		{op: "div", n: 8, a: 2, b: 3},
		{op: "div", n: 8, a: 1, b: -3},
		{op: "div", n: 8, a: 1, b: 0},
		{op: "div", n: 8, a: 0x1p-1000, b: 0x1.8p60},
		{op: "div", n: 8, a: 0x1p-1074, b: 3},
		{op: "div", n: 8, a: 0x1.8p-1073, b: 2},
		{op: "div", n: 8, a: 1e-310, b: 7},
		{op: "div", n: 8, a: -1e-310, b: 1e-5},
		{op: "div", n: 8, a: max64, b: 0.5},
		{op: "div", n: 8, a: -max64, b: 0.5},
		{op: "div", n: 8, a: 5, b: 0x1p-1070},
		{op: "sqrt", n: 8, b: 2},
		{op: "sqrt", n: 8, b: 3},
		{op: "sqrt", n: 8, b: 0.5},
		{op: "sqrt", n: 8, b: 2.25},
		{op: "sqrt", n: 8, b: 0x1.0000000000001p0},
		{op: "sqrt", n: 8, b: 0x1p-1074},
		{op: "sqrt", n: 8, b: 0x1.8p-1073},
		{op: "sqrt", n: 8, b: max64},
		{op: "cvtsi", n: 8, i: 1<<53 + 1},
		{op: "cvtsi", n: 8, i: -(1<<53 + 1)},
		{op: "cvtsi", n: 8, i: 1<<62 + 1<<10 + 1},
		{op: "cvtsi", n: 8, i: math.MaxInt64},
		{op: "cvtsi", n: 8, i: math.MinInt64},
		{op: "cvtsi", n: 8, i: 3},
		{op: "add", n: 4, a: 1, b: 0x1p-30},
		{op: "add", n: 4, a: -1, b: -0x1p-30},
		{op: "add", n: 4, a: max32, b: max32},
		{op: "add", n: 4, a: 0x1p-126, b: -0x1p-149},
		{op: "sub", n: 4, a: 1, b: 0x1p-30},
		{op: "mul", n: 4, a: 0x1.000002p0, b: 0x1.000002p0},
		{op: "mul", n: 4, a: 0x1p-100, b: 0x1.8p-49},
		{op: "mul", n: 4, a: 0x1p-80, b: -0x1p-80},
		{op: "mul", n: 4, a: 0x1.fffffep-1, b: 0x1p-126},
		{op: "mul", n: 4, a: max32, b: 2},
		{op: "div", n: 4, a: 1, b: 3},
		{op: "div", n: 4, a: -2, b: 3},
		{op: "div", n: 4, a: 0x1p-149, b: 3},
		{op: "div", n: 4, a: max32, b: 0.5},
		{op: "sqrt", n: 4, b: 2},
		{op: "sqrt", n: 4, b: 2.25},
		{op: "sqrt", n: 4, b: 0x1p-149},
		{op: "cvtsi", n: 4, i: 16777219},
		{op: "cvtsi", n: 4, i: -16777219},
		{op: "cvtsi", n: 4, i: 1<<24 + 1},
		{op: "cvtsi", n: 4, i: 1<<40 + 1},
		{op: "cvtsi", n: 4, i: math.MaxInt64},
		{op: "cvtsd2ss", n: 4, b: 1 + 0x1p-30},
		{op: "cvtsd2ss", n: 4, b: -1 - 0x1p-30},
		{op: "cvtsd2ss", n: 4, b: 1.0 / 3},
		{op: "cvtsd2ss", n: 4, b: 1e39},
		{op: "cvtsd2ss", n: 4, b: -1e39},
		{op: "cvtsd2ss", n: 4, b: max32 * (1 + 0x1p-40)},
		{op: "cvtsd2ss", n: 4, b: 1e-46},
		{op: "cvtsd2ss", n: 4, b: -1e-46},
		{op: "cvtsd2ss", n: 4, b: 0x1.000001p-140},
		{op: "cvtsd2ss", n: 4, b: 0x1.ffffffp-127},
	} {
		// The operands of a float32 instruction are float32s; a float64
		// becomes one only by CVTSD2SS.
		in := 8
		if tc.n == 4 && tc.op != "cvtsd2ss" {
			in = 4
			if float64(float32(tc.a)) != tc.a || float64(float32(tc.b)) != tc.b {
				t.Fatalf("%s %g %g: not float32s", tc.op, tc.a, tc.b)
			}
		}
		w := tc.n/4 - 1 // the index of the instructions
		for rc := range uint32(4) {
			want := ieee(exactly(tc.op, tc.a, tc.b, tc.i, bigModes[rc]), tc.n, bigModes[rc])
			wantBits := math.Float64bits(want)
			if tc.n == 4 {
				wantBits = uint64(math.Float32bits(float32(want)))
			}
			for p, code := range [][]byte{scalar[tc.op][w], packed[tc.op][w]} {
				if code == nil || p == 1 && tc.op == "cvtsi" && int64(int32(tc.i)) != tc.i {
					continue
				}
				r := interpret(t, code, 0x1f80|rc<<13, func(r *registers) {
					r.gpr[0] = uint64(tc.i)
					for j := 0; j < 16; j += in {
						setFloat(r.zmm[0][j:], in, tc.a)
						setFloat(r.zmm[1][j:], in, tc.b)
						if tc.op == "cvtsi" {
							setLane(r.zmm[1][j:], 4, uint64(tc.i))
						}
					}
				})
				lanes := 1
				if p == 1 {
					lanes = 16 / max(in, tc.n)
				}
				for j := range lanes {
					if got := lane(r.zmm[0][j*tc.n:], tc.n); got != wantBits {
						t.Errorf("% x (%s %g %g %d) rounding %d: lane %d is %#x, want %#x (%g)",
							code, tc.op, tc.a, tc.b, tc.i, rc, j, got, wantBits, want)
					}
				}
			}
		}
	}
}

// A sum that is exactly zero is -0 when rounding down, CVTSD2SI rounds as
// MXCSR says, and HADDPD and DPPD round their sums and products.
func TestRoundingSpecialCases(t *testing.T) {
	minus := math.Copysign(0, -1)
	type row struct {
		name string
		code []byte
		a, b [2]float64 // xmm0 and xmm1
		want [4]float64 // in xmm0 or, as an integer, rax
	}
	for _, tc := range []row{
		{"addsd 1+-1", []byte{0xf2, 0x0f, 0x58, 0xc1}, [2]float64{1}, [2]float64{-1}, [4]float64{0, minus, 0, 0}},
		{"subsd 0-0", []byte{0xf2, 0x0f, 0x5c, 0xc1}, [2]float64{0}, [2]float64{0}, [4]float64{0, minus, 0, 0}},
		{"addsd -0+-0", []byte{0xf2, 0x0f, 0x58, 0xc1}, [2]float64{minus}, [2]float64{minus}, [4]float64{minus, minus, minus, minus}},
		{"addsd 0+0", []byte{0xf2, 0x0f, 0x58, 0xc1}, [2]float64{0}, [2]float64{0}, [4]float64{0, 0, 0, 0}},
		{"mulsd -1*0", []byte{0xf2, 0x0f, 0x59, 0xc1}, [2]float64{-1}, [2]float64{0}, [4]float64{minus, minus, minus, minus}},
		{"divsd 1/0", []byte{0xf2, 0x0f, 0x5e, 0xc1}, [2]float64{1}, [2]float64{0}, [4]float64{math.Inf(1), math.Inf(1), math.Inf(1), math.Inf(1)}},
		{"haddpd", []byte{0x66, 0x0f, 0x7c, 0xc1}, [2]float64{1, -0x1p-60}, [2]float64{-1, -0x1p-60},
			[4]float64{1, 1 - 0x1p-53, 1, 1 - 0x1p-53}},
		{"dppd", []byte{0x66, 0x0f, 0x3a, 0x41, 0xc1, 0x31}, [2]float64{1, 1}, [2]float64{1, -0x1p-60},
			[4]float64{1, 1 - 0x1p-53, 1, 1 - 0x1p-53}},
		{"dppd products", []byte{0x66, 0x0f, 0x3a, 0x41, 0xc1, 0x31}, [2]float64{0x1.0000000000001p0, -1}, [2]float64{0x1.0000000000001p0, 1},
			[4]float64{0x1p-51, 0x1p-51, 0x1.8p-51, 0x1p-51}},
	} {
		for rc := range uint32(4) {
			r := interpret(t, tc.code, 0x1f80|rc<<13, func(r *registers) {
				for j := range 2 {
					setFloat(r.zmm[0][8*j:], 8, tc.a[j])
					setFloat(r.zmm[1][8*j:], 8, tc.b[j])
				}
			})
			if got := le.Uint64(r.zmm[0][:]); got != math.Float64bits(tc.want[rc]) {
				t.Errorf("%s rounding %d: %#x, want %g", tc.name, rc, got, tc.want[rc])
			}
		}
	}
	// CVTSD2SI rax,xmm1, and CVTDQ2PS xmm0,xmm1 of 16777219 in each lane.
	for _, tc := range []struct {
		v    float64
		want [4]int64
	}{
		{2.5, [4]int64{2, 2, 3, 2}},
		{-2.5, [4]int64{-2, -3, -2, -2}},
		{1.5, [4]int64{2, 1, 2, 1}},
		{0x1p-1074, [4]int64{0, 0, 1, 0}},
		{-0x1p-1074, [4]int64{0, -1, 0, 0}},
	} {
		for rc := range uint32(4) {
			r := interpret(t, []byte{0xf2, 0x48, 0x0f, 0x2d, 0xc1}, 0x1f80|rc<<13, func(r *registers) {
				setFloat(r.zmm[1][:], 8, tc.v)
			})
			if int64(r.gpr[0]) != tc.want[rc] {
				t.Errorf("cvtsd2si %g rounding %d: %d, want %d", tc.v, rc, int64(r.gpr[0]), tc.want[rc])
			}
		}
	}
	for rc, want := range [4]float32{16777220, 16777218, 16777220, 16777218} {
		r := interpret(t, []byte{0x0f, 0x5b, 0xc1}, 0x1f80|uint32(rc)<<13, func(r *registers) {
			for j := range 4 {
				setLane(r.zmm[1][4*j:], 4, 16777219)
			}
		})
		for j := range 4 {
			if got := math.Float32frombits(uint32(lane(r.zmm[0][4*j:], 4))); got != want {
				t.Errorf("cvtdq2ps rounding %d: lane %d is %g, want %g", rc, j, got, want)
			}
		}
	}
}

// With DAZ, a denormal operand is a zero of its sign: the reviewer's case
// is DAZ with rounding up, which adds the least denormal to itself.
func TestDenormalsAreZero(t *testing.T) {
	code := []byte{
		0xc7, 0x02, 0xc0, 0x5f, 0x00, 0x00, // mov dword [rdx],0x5fc0
		0x0f, 0xae, 0x12, // ldmxcsr [rdx]
		0xf2, 0x0f, 0x5e, 0xd3, // divsd xmm2,xmm3
		0xb8, 0x01, 0x00, 0x00, 0x00, // mov eax,1
		0x66, 0x48, 0x0f, 0x6e, 0xe0, // movq xmm4,rax
		0xf2, 0x0f, 0x58, 0xe4, // addsd xmm4,xmm4
	}
	r := interpret(t, code, 0x1f80, func(r *registers) {
		setFloat(r.zmm[2][:], 8, 100)
		setFloat(r.zmm[3][:], 8, 3)
	})
	if got := le.Uint64(r.zmm[4][:]); got != 0 {
		t.Errorf("addsd of the least denormal with DAZ: %#x, want 0", got)
	}
	if got := le.Uint64(r.zmm[2][:]); got != math.Float64bits(0x1.0aaaaaaaaaaabp5) {
		t.Errorf("divsd 100/3 rounding up: %#x", got)
	}
	code[3] = 0x1f // MXCSR 0x1fc0: DAZ alone
	r = interpret(t, code, 0x1f80, func(*registers) {})
	if got := le.Uint64(r.zmm[4][:]); got != 0 {
		t.Errorf("addsd of the least denormal with DAZ alone: %#x, want 0", got)
	}
	code[2] = 0x80 // MXCSR 0x1f80
	r = interpret(t, code, 0x1f80, func(*registers) {})
	if got := le.Uint64(r.zmm[4][:]); got != 2 {
		t.Errorf("addsd of the least denormal: %#x, want 2", got)
	}

	const daz = 0x1fc0
	minus := math.Copysign(0, -1)
	for _, tc := range []struct {
		name   string
		code   []byte
		a, b   float64 // xmm0 and xmm1
		mxcsr  uint32
		result func(r *registers) uint64
		want   uint64
	}{
		{"mulsd -denormal", []byte{0xf2, 0x0f, 0x59, 0xc1}, -0x1p-1050, 0x1p100, daz, xmm0, math.Float64bits(minus)},
		{"sqrtsd denormal", []byte{0xf2, 0x0f, 0x51, 0xc1}, 0, 0x1p-1050, daz, xmm0, 0},
		{"mulps denormal", []byte{0x0f, 0x59, 0xc1}, 1, 0x1p-140, daz, xmm0, 0},
		{"minsd denormal", []byte{0xf2, 0x0f, 0x5d, 0xc1}, 0x1p-1050, 1, daz, xmm0, 0},
		{"cvtsd2ss denormal", []byte{0xf2, 0x0f, 0x5a, 0xc1}, 0, -0x1p-1050, daz, xmm0, 1 << 31},
		{"cvtss2sd denormal", []byte{0xf3, 0x0f, 0x5a, 0xc1}, 0, 0x1p-140, daz, xmm0, 0},
		{"cvtsd2si denormal up", []byte{0xf2, 0x48, 0x0f, 0x2d, 0xc1}, 0, 0x1p-1050, daz | 2<<13, rax, 0},
		{"cvtsd2si denormal up without DAZ", []byte{0xf2, 0x48, 0x0f, 0x2d, 0xc1}, 0, 0x1p-1050, 0x1f80 | 2<<13, rax, 1},
		{"comisd denormal,0", []byte{0x66, 0x0f, 0x2f, 0xc1}, 0x1p-1050, 0, daz, flags, ZF},
		{"comisd denormal,0 without DAZ", []byte{0x66, 0x0f, 0x2f, 0xc1}, 0x1p-1050, 0, 0x1f80, flags, 0},
		{"cmpeqsd denormal,-0", []byte{0xf2, 0x0f, 0xc2, 0xc1, 0x00}, 0x1p-1050, minus, daz, xmm0, ^uint64(0)},
	} {
		r := interpret(t, tc.code, tc.mxcsr, func(r *registers) {
			in := 8
			if tc.code[0] == 0xf3 || tc.code[0] == 0x0f {
				in = 4
			}
			for j := 0; j < 16; j += in {
				setFloat(r.zmm[0][j:], in, tc.a)
				setFloat(r.zmm[1][j:], in, tc.b)
			}
		})
		if got := tc.result(&r); got != tc.want {
			t.Errorf("%s: %#x, want %#x", tc.name, got, tc.want)
		}
	}
}

func xmm0(r *registers) uint64  { return le.Uint64(r.zmm[0][:]) }
func rax(r *registers) uint64   { return r.gpr[0] }
func flags(r *registers) uint64 { return r.flags & (ZF | PF | CF) }

// With FTZ and underflow masked, a result that is a denormal is a zero of
// its sign, and underflow and precision are exceptions that happened. A
// result is a denormal as rounded as if its exponent had no bound: the
// reviewer's case is a product that is one exactly.
func TestFlushToZero(t *testing.T) {
	code := []byte{
		0xc7, 0x02, 0x80, 0x9f, 0x00, 0x00, // mov dword [rdx],0x9f80
		0x0f, 0xae, 0x12, // ldmxcsr [rdx]
		0x48, 0xb8, 0, 0, 0, 0, 0, 0, 0x10, 0x00, // mov rax,0x0010000000000000
		0x66, 0x48, 0x0f, 0x6e, 0xe0, // movq xmm4,rax
		0x48, 0xb8, 0, 0, 0, 0, 0, 0, 0xe0, 0x3f, // mov rax,0x3fe0000000000000
		0x66, 0x48, 0x0f, 0x6e, 0xe8, // movq xmm5,rax
		0xf2, 0x0f, 0x59, 0xe5, // mulsd xmm4,xmm5
	}
	r := interpret(t, code, 0x1f80, func(*registers) {})
	if got := le.Uint64(r.zmm[4][:]); got != 0 || r.mxcsr&0x30 != 0x30 {
		t.Errorf("mulsd 2^-1022 by 0.5 with FTZ: %#x and MXCSR %#x, want 0 and 0x9fb0", got, r.mxcsr)
	}
	code[3] = 0x1f // MXCSR 0x1f80
	r = interpret(t, code, 0x1f80, func(*registers) {})
	if got := le.Uint64(r.zmm[4][:]); got != 0x0008000000000000 {
		t.Errorf("mulsd 2^-1022 by 0.5: %#x, want 0x0008000000000000", got)
	}

	const ftz = 0x9f80
	minus := math.Copysign(0, -1)
	for _, tc := range []struct {
		name  string
		code  []byte
		a, b  float64 // xmm0 and xmm1
		mxcsr uint32
		want  uint64 // xmm0
	}{
		{"mulsd negative", []byte{0xf2, 0x0f, 0x59, 0xc1}, -0x1p-1022, 0.5, ftz, math.Float64bits(minus)},
		{"divsd", []byte{0xf2, 0x0f, 0x5e, 0xc1}, 0x1p-1022, 3, ftz, 0},
		{"addsd of a denormal", []byte{0xf2, 0x0f, 0x58, 0xc1}, 0x1p-1050, 0, ftz, 0},
		{"subsd", []byte{0xf2, 0x0f, 0x5c, 0xc1}, 0x1.0000000000001p-1022, 0x1p-1022, ftz, 0},
		{"mulsd underflow rounding up", []byte{0xf2, 0x0f, 0x59, 0xc1}, 0x1p-600, 0x1p-500, ftz | 2<<13, 0},
		{"mulpd", []byte{0x66, 0x0f, 0x59, 0xc1}, 0x1p-1000, 0x1p-30, ftz, 0},
		{"mulsd of a normal result", []byte{0xf2, 0x0f, 0x59, 0xc1}, 0x1p-1000, 0x1p-22, ftz, math.Float64bits(0x1p-1022)},
		// (1 - 2^-53)·2^-1022 rounds to 2^-1022 as a denormal, but is
		// less with more exponent; slightly more than 2^-1022 is not.
		{"mulsd up to the least normal", []byte{0xf2, 0x0f, 0x59, 0xc1}, 0x1.fffffffffffffp-1, 0x1p-1022, ftz, 0},
		{"mulsd up to the least normal without FTZ", []byte{0xf2, 0x0f, 0x59, 0xc1}, 0x1.fffffffffffffp-1, 0x1p-1022, 0x1f80, math.Float64bits(0x1p-1022)},
		{"mulsd above the least normal", []byte{0xf2, 0x0f, 0x59, 0xc1}, 0x1.fffffffffffffp-1, 0x1.0000000000001p-1022, ftz, math.Float64bits(0x1p-1022)},
		{"divsd up to the least normal", []byte{0xf2, 0x0f, 0x5e, 0xc1}, 0x1.fffffffffffffp-1022, 2, ftz, 0},
		{"mulss", []byte{0xf3, 0x0f, 0x59, 0xc1}, 0x1p-126, 0.5, ftz, 0},
		{"mulss up to the least normal", []byte{0xf3, 0x0f, 0x59, 0xc1}, 0x1.fffffep-1, 0x1p-126, ftz, 0},
		{"mulss up to the least normal without FTZ", []byte{0xf3, 0x0f, 0x59, 0xc1}, 0x1.fffffep-1, 0x1p-126, 0x1f80, uint64(math.Float32bits(0x1p-126))},
		{"cvtsd2ss", []byte{0xf2, 0x0f, 0x5a, 0xc1}, 1, -0x1p-130, ftz, 1 << 31},
		{"cvtsd2ss up to the least normal", []byte{0xf2, 0x0f, 0x5a, 0xc1}, 1, 0x1.fffffep-127, ftz, 0},
		{"minsd of a denormal", []byte{0xf2, 0x0f, 0x5d, 0xc1}, 0x1p-1050, 1, ftz, math.Float64bits(0x1p-1050)},
	} {
		r := interpret(t, tc.code, tc.mxcsr, func(r *registers) {
			in := 8
			if tc.code[0] == 0xf3 || tc.code[0] == 0x0f {
				in = 4
			}
			for j := 0; j < 16; j += in {
				setFloat(r.zmm[0][j:], in, tc.a)
				setFloat(r.zmm[1][j:], in, tc.b)
			}
		})
		n := 8
		if tc.code[0] == 0xf3 || tc.code[2] == 0x5a {
			n = 4
		}
		if got := lane(r.zmm[0][:], n); got != tc.want {
			t.Errorf("%s: %#x, want %#x", tc.name, got, tc.want)
		}
	}
}
