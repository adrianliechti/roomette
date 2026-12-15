//go:build arm64 || amd64

package kernel

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"
)

// A v128 is a vector as the memory has it.
type v128 [16]byte

// lane is lane i of a vector of lanes of 1 << s bytes, unsigned.
func (v v128) lane(s, i int) uint64 {
	switch s {
	case 0:
		return uint64(v[i])
	case 1:
		return uint64(binary.LittleEndian.Uint16(v[2*i:]))
	case 2:
		return uint64(binary.LittleEndian.Uint32(v[4*i:]))
	}
	return binary.LittleEndian.Uint64(v[8*i:])
}

// slane is the lane, signed.
func (v v128) slane(s, i int) int64 {
	bits := 8 << s
	return int64(v.lane(s, i)<<(64-bits)) >> (64 - bits)
}

func (v *v128) set(s, i int, x uint64) {
	switch s {
	case 0:
		v[i] = byte(x)
	case 1:
		binary.LittleEndian.PutUint16(v[2*i:], uint16(x))
	case 2:
		binary.LittleEndian.PutUint32(v[4*i:], uint32(x))
	default:
		binary.LittleEndian.PutUint64(v[8*i:], x)
	}
}

// lanewise makes a vector of lanes of 1 << s bytes from f of each.
func lanewise(s int, f func(i int) uint64) (r v128) {
	for i := range 16 >> s {
		r.set(s, i, f(i))
	}
	return r
}

func ones(b bool) uint64 {
	if b {
		return ^uint64(0)
	}
	return 0
}

func sat(v, lo, hi int64) uint64 { return uint64(max(lo, min(hi, v))) }

// refBinary is what vector instruction sub makes of x and y, and whether
// it is one of two vectors.
func refBinary(sub uint32, x, y v128) (v128, bool) {
	switch {
	case sub >= 0x23 && sub <= 0x40 || sub >= 0xd6 && sub <= 0xdb:
		s, k := int(sub-0x23)/10, int(sub-0x23)%10
		if sub >= 0xd6 {
			s, k = 3, [...]int{0, 1, 2, 4, 6, 8}[sub-0xd6]
		}
		return lanewise(s, func(i int) uint64 {
			a, b, sa, sb := x.lane(s, i), y.lane(s, i), x.slane(s, i), y.slane(s, i)
			return ones([...]bool{a == b, a != b, sa < sb, a < b, sa > sb, a > b, sa <= sb, a <= b, sa >= sb, a >= b}[k])
		}), true
	case sub >= 0x4e && sub <= 0x51:
		return lanewise(3, func(i int) uint64 {
			a, b := x.lane(3, i), y.lane(3, i)
			return [...]uint64{a & b, a &^ b, a | b, a ^ b}[sub-0x4e]
		}), true
	case sub == 0x65, sub == 0x66, sub == 0x85, sub == 0x86:
		s := int(sub-0x65) / 0x20 // of the narrow lanes
		n := 16 >> (s + 1)
		bits := 8 << s
		return lanewise(s, func(i int) uint64 {
			var v int64
			if i < n {
				v = x.slane(s+1, i)
			} else {
				v = y.slane(s+1, i-n)
			}
			if sub%2 == 0 {
				return sat(v, 0, 1<<bits-1)
			}
			return sat(v, -1<<(bits-1), 1<<(bits-1)-1)
		}), true
	case sub == 0x6e, sub == 0x8e, sub == 0xae, sub == 0xce:
		s := int(sub-0x6e) / 0x20
		return lanewise(s, func(i int) uint64 { return x.lane(s, i) + y.lane(s, i) }), true
	case sub == 0x71, sub == 0x91, sub == 0xb1, sub == 0xd1:
		s := int(sub-0x71) / 0x20
		return lanewise(s, func(i int) uint64 { return x.lane(s, i) - y.lane(s, i) }), true
	case sub == 0x95, sub == 0xb5, sub == 0xd5:
		s := int(sub-0x75) / 0x20
		return lanewise(s, func(i int) uint64 { return x.lane(s, i) * y.lane(s, i) }), true
	case sub >= 0x76 && sub <= 0x79, sub >= 0x96 && sub <= 0x99, sub >= 0xb6 && sub <= 0xb9:
		s, k := int(sub-0x76)/0x20, int(sub-0x76)%0x20
		return lanewise(s, func(i int) uint64 {
			a, b, sa, sb := x.lane(s, i), y.lane(s, i), x.slane(s, i), y.slane(s, i)
			switch k {
			case 0:
				return uint64(min(sa, sb))
			case 1:
				return min(a, b)
			case 2:
				return uint64(max(sa, sb))
			}
			return max(a, b)
		}), true
	}
	return v128{}, false
}

// refUnary is what vector instruction sub makes of x.
func refUnary(sub uint32, x v128) (v128, bool) {
	switch {
	case sub == 0x4d:
		return lanewise(3, func(i int) uint64 { return ^x.lane(3, i) }), true
	case sub >= 0x87 && sub <= 0x8a, sub >= 0xa7 && sub <= 0xaa, sub >= 0xc7 && sub <= 0xca:
		s, k := int(sub-0x87)/0x20, int(sub-0x87)%0x20
		half := (k % 2) * (8 >> s)
		return lanewise(s+1, func(i int) uint64 {
			if k < 2 {
				return uint64(x.slane(s, i+half))
			}
			return x.lane(s, i+half)
		}), true
	}
	return v128{}, false
}

// refShift is what shift sub makes of x by n.
func refShift(sub uint32, x v128, n uint32) v128 {
	s, k := int(sub-0x6b)/0x20, int(sub-0x6b)%0x20
	c := n % uint32(8<<s)
	return lanewise(s, func(i int) uint64 {
		switch k {
		case 0:
			return x.lane(s, i) << c
		case 1:
			return uint64(x.slane(s, i) >> c)
		}
		return x.lane(s, i) >> c
	})
}

// The test's memory: two vectors and a mask, a scalar, and where results go.
const (
	atX, atY, atMask, atScalar, atOut = 16, 32, 48, 80, 96
)

func simd(sub uint32, imm ...byte) []byte {
	return cat([]byte{0xfd}, leb(uint64(sub)), imm)
}

// memarg is an alignment and an offset.
func memarg(align, off uint64) []byte { return cat(leb(align), leb(off)) }

func loadV(at uint64) []byte  { return cat(i32c(0), simd(0, memarg(4, at)...)) }
func storeV(at uint64) []byte { return simd(11, memarg(4, at)...) }

// vectors are the operands of the tests: edges, then random ones.
func vectors() []v128 {
	edges := []byte{0, 1, 0x7f, 0x80, 0xff, 0xfe, 0x81, 0x40}
	var vs []v128
	for _, e := range edges {
		var v v128
		for i := range v {
			v[i] = e
		}
		vs = append(vs, v)
	}
	r := rand.New(rand.NewSource(1))
	for range 24 {
		var v v128
		for i := range v {
			v[i] = edges[r.Intn(len(edges))]
			if r.Intn(2) == 0 {
				v[i] = byte(r.Intn(256))
			}
		}
		vs = append(vs, v)
	}
	return vs
}

// vinstance makes an instance of m with a page of memory that the test sees.
func vinstance(t *testing.T, m tmod) (*Instance, []byte) {
	t.Helper()
	mod, err := Decode(m.bytes())
	if err != nil {
		t.Fatal(err)
	}
	mem := make([]byte, pageSize)
	inst, err := Instantiate(mod, Options{Memory: mem})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(inst.Close)
	return inst, mem
}

// forms are the ways the operands reach an instruction: from registers,
// through vector locals in the frame, and from the slots of the operand
// stack, where the start of a block puts them.
var forms = []string{"regs", "locals", "slots"}

// vargs loads n vectors, from atX on, in form f, and returns the code
// and the locals it needs.
func vargs(n int, f string) ([]byte, []ValType) {
	var b []byte
	var locals []ValType
	for i := range n {
		b = cat(b, loadV(uint64(atX+16*i)))
	}
	switch f {
	case "locals":
		for i := range n {
			locals = append(locals, V128)
			b = cat(b, set(uint64(n-1-i)))
		}
		for i := range n {
			b = cat(b, get(uint64(i)))
		}
	case "slots":
		b = cat(b, block(void), end)
	}
	return b, locals
}

func TestVectorOps(t *testing.T) {
	var subs []uint32
	for sub := uint32(0); sub < 0x100; sub++ {
		if _, ok := refBinary(sub, v128{}, v128{}); ok {
			subs = append(subs, sub)
		} else if _, ok := refUnary(sub, v128{}); ok {
			subs = append(subs, sub)
		} else if isVShift(sub) {
			subs = append(subs, sub)
		}
	}
	var funcs []tfunc
	for _, sub := range subs {
		for _, f := range forms {
			n := 2
			if _, ok := refUnary(sub, v128{}); ok {
				n = 1
			}
			ops, locals := vargs(n, f)
			if isVShift(sub) {
				ops, locals = vargs(1, f)
				ops = cat(ops, i32c(0), []byte{0x28, 2}, leb(atScalar))
			}
			funcs = append(funcs, tfunc{name: fmt.Sprintf("%x-%s", sub, f), locals: locals,
				body: cat(i32c(0), ops, simd(sub), storeV(atOut))})
		}
	}
	inst, mem := vinstance(t, tmod{funcs: funcs})
	vs := vectors()
	counts := []uint32{0, 1, 3, 7, 8, 9, 15, 16, 17, 31, 32, 33, 63, 64, 65, 0x80000001, 0xffffffff}
	for _, sub := range subs {
		for _, f := range forms {
			name := fmt.Sprintf("%x-%s", sub, f)
			for i, x := range vs {
				y := vs[(i*7+3)%len(vs)]
				var want v128
				var what string
				switch {
				case isVShift(sub):
					n := counts[i%len(counts)]
					binary.LittleEndian.PutUint32(mem[atScalar:], n)
					want, what = refShift(sub, x, n), fmt.Sprintf("%x by %d", x, n)
				default:
					if w, ok := refBinary(sub, x, y); ok {
						want, what = w, fmt.Sprintf("%x, %x", x, y)
					} else {
						want, _ = refUnary(sub, x)
						what = fmt.Sprintf("%x", x)
					}
				}
				copy(mem[atX:], x[:])
				copy(mem[atY:], y[:])
				run(t, inst, name)
				if got := v128(mem[atOut : atOut+16]); got != want {
					t.Errorf("fd %#x (%s) of %s = %x, want %x", sub, f, what, got, want)
					break
				}
			}
		}
	}
}

// vfn is a test function: what it is called, what it returns and its body.
type vfn struct {
	name    string
	results []ValType
	locals  []ValType
	body    []byte
	check   func(t *testing.T, mem []byte, got uint64) // after it ran
}

func runVfns(t *testing.T, fns []vfn, prepare func(mem []byte, round int), rounds int) {
	t.Helper()
	var funcs []tfunc
	for _, f := range fns {
		funcs = append(funcs, tfunc{name: f.name, results: f.results, locals: f.locals, body: f.body})
	}
	inst, mem := vinstance(t, tmod{funcs: funcs})
	for round := range rounds {
		for _, f := range fns {
			prepare(mem, round)
			got := run(t, inst, f.name)
			f.check(t, mem, got)
		}
	}
}

func outIs(want func(mem []byte) v128) func(t *testing.T, mem []byte, got uint64) {
	return func(t *testing.T, mem []byte, _ uint64) {
		t.Helper()
		if w, got := want(mem), v128(mem[atOut:atOut+16]); got != w {
			t.Errorf("got %x, want %x", got, w)
		}
	}
}

func TestVectorAccess(t *testing.T) {
	vs := vectors()
	var x, y, mask v128
	var scalar uint64
	prepare := func(mem []byte, round int) {
		x, y, mask = vs[round%len(vs)], vs[(round*5+1)%len(vs)], vs[(round*3+2)%len(vs)]
		scalar = binary.LittleEndian.Uint64(vs[(round*11+5)%len(vs)][:]) ^ uint64(round)*0x9e3779b97f4a7c15
		copy(mem[atX:], x[:])
		copy(mem[atY:], y[:])
		copy(mem[atMask:], mask[:])
		binary.LittleEndian.PutUint64(mem[atScalar:], scalar)
		for i := range 16 {
			mem[atOut+i] = 0xa5
		}
	}
	var fns []vfn
	add := func(name string, body []byte, want func(mem []byte) v128) {
		fns = append(fns, vfn{name: name, body: body, check: func(t *testing.T, mem []byte, got uint64) {
			t.Helper()
			if w, got := want(mem), v128(mem[atOut:atOut+16]); got != w {
				t.Errorf("%s: got %x, want %x (x %x, y %x)", name, got, w, x, y)
			}
		}})
	}
	ret := func(name string, results []ValType, body []byte, want func() uint64) {
		fns = append(fns, vfn{name: name, results: results, body: body, check: func(t *testing.T, mem []byte, got uint64) {
			t.Helper()
			w := want()
			if results[0] == I32 || results[0] == F32 {
				got, w = got&0xffffffff, w&0xffffffff
			}
			if got != w {
				t.Errorf("%s: got %#x, want %#x (x %x)", name, got, w, x)
			}
		}})
	}
	// Loads: whole, extended, splat, zero-extended; at an offset that is
	// not aligned.
	for _, sub := range []uint32{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 0x5c, 0x5d} {
		add(fmt.Sprintf("load-%x", sub), cat(i32c(0), i32c(3), simd(sub, memarg(0, atY-3)...), storeV(atOut)), func(mem []byte) (r v128) {
			src := v128(mem[atY : atY+16])
			switch {
			case sub == 0:
				return src
			case sub <= 6:
				s := int(sub-1) / 2
				return lanewise(s+1, func(i int) uint64 {
					if sub%2 == 1 {
						return uint64(src.slane(s, i))
					}
					return src.lane(s, i)
				})
			case sub <= 10:
				s := int(sub - 7)
				return lanewise(s, func(int) uint64 { return src.lane(s, 0) })
			case sub == 0x5c:
				r.set(2, 0, src.lane(2, 0))
			default:
				r.set(3, 0, src.lane(3, 0))
			}
			return r
		})
	}
	// Lanes in and out of memory.
	for s := range 4 {
		for _, l := range []int{0, 1, 16>>s - 1} {
			add(fmt.Sprintf("loadlane-%d-%d", s, l), cat(i32c(0), i32c(0), loadV(atX), simd(uint32(0x54+s), cat(memarg(0, atY+1), []byte{byte(l)})...), storeV(atOut)),
				func(mem []byte) v128 {
					r := x
					r.set(s, l, v128(mem[atY+1:atY+17]).lane(s, 0))
					return r
				})
			add(fmt.Sprintf("storelane-%d-%d", s, l), cat(i32c(0), loadV(atX), simd(uint32(0x58+s), cat(memarg(0, atOut+1), []byte{byte(l)})...)),
				func(mem []byte) v128 {
					var r v128
					for i := range r {
						r[i] = 0xa5
					}
					var lane v128
					lane.set(s, 0, x.lane(s, l))
					copy(r[1:1+1<<s], lane[:])
					return r
				})
		}
	}
	// Constants.
	for i, c := range []v128{{}, {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		{1, 2, 3, 4, 5, 6, 7, 8, 1, 2, 3, 4, 5, 6, 7, 8}, {1, 2, 3, 4, 5, 6, 7, 8}, {8: 9}, {0x80, 0, 0, 0, 0, 0, 0, 0xf0, 0x12, 0x34, 0, 0, 0, 0, 0x56, 0x78}} {
		add(fmt.Sprintf("const-%d", i), cat(i32c(0), simd(0x0c, c[:]...), storeV(atOut)), func([]byte) v128 { return c })
	}
	// Shuffles: from x, from y, from both.
	for i, idx := range [][16]byte{{15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1, 0}, {16, 17, 31, 30, 16, 16, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29},
		{4, 5, 6, 7, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1}, {0, 16, 1, 17, 2, 18, 3, 19, 31, 15, 30, 14, 29, 13, 28, 12}} {
		add(fmt.Sprintf("shuffle-%d", i), cat(i32c(0), loadV(atX), loadV(atY), simd(0x0d, idx[:]...), storeV(atOut)), func([]byte) (r v128) {
			for j, k := range idx {
				if k < 16 {
					r[j] = x[k]
				} else {
					r[j] = y[k-16]
				}
			}
			return r
		})
	}
	// Splats, from integers and floats.
	scalarLoad := [...][]byte{{0x28, 2}, {0x28, 2}, {0x28, 2}, {0x29, 3}, {0x2a, 2}, {0x2b, 3}}
	for k := range 6 {
		s := [...]int{0, 1, 2, 3, 2, 3}[k]
		add(fmt.Sprintf("splat-%d", k), cat(i32c(0), i32c(0), scalarLoad[k], leb(atScalar), simd(uint32(0x0f+k)), storeV(atOut)), func([]byte) v128 {
			return lanewise(s, func(int) uint64 { return scalar })
		})
	}
	// Extracts and replaces, at the first lane, one in between and the last.
	type laneOp struct {
		sub    uint32
		s      int
		signed bool
		result ValType
	}
	for _, o := range []laneOp{{0x15, 0, true, I32}, {0x16, 0, false, I32}, {0x18, 1, true, I32}, {0x19, 1, false, I32},
		{0x1b, 2, false, I32}, {0x1d, 3, false, I64}, {0x1f, 2, false, F32}, {0x21, 3, false, F64}} {
		for _, l := range []int{0, 1, 16>>o.s - 1} {
			reinterpret := []byte{}
			results := []ValType{o.result}
			switch o.result {
			case F32:
				reinterpret, results = []byte{0xbc}, []ValType{I32}
			case F64:
				reinterpret, results = []byte{0xbd}, []ValType{I64}
			}
			ret(fmt.Sprintf("extract-%x-%d", o.sub, l), results, cat(loadV(atX), simd(o.sub, byte(l)), reinterpret), func() uint64 {
				if o.signed {
					return uint64(x.slane(o.s, l))
				}
				return x.lane(o.s, l)
			})
		}
	}
	for k, sub := range []uint32{0x17, 0x1a, 0x1c, 0x1e, 0x20, 0x22} {
		s := [...]int{0, 1, 2, 3, 2, 3}[k]
		load := [...][]byte{{0x28, 2}, {0x28, 2}, {0x28, 2}, {0x29, 3}, {0x2a, 2}, {0x2b, 3}}[k]
		for _, l := range []int{0, 1, 16>>s - 1} {
			add(fmt.Sprintf("replace-%x-%d", sub, l), cat(i32c(0), loadV(atX), i32c(0), load, leb(atScalar), simd(sub, byte(l)), storeV(atOut)), func([]byte) v128 {
				r := x
				r.set(s, l, scalar)
				return r
			})
		}
	}
	// Bit selection, and select of vectors on each outcome.
	add("bitselect", cat(i32c(0), loadV(atX), loadV(atY), loadV(atMask), simd(0x52), storeV(atOut)), func([]byte) v128 {
		return lanewise(3, func(i int) uint64 { return x.lane(3, i)&mask.lane(3, i) | y.lane(3, i)&^mask.lane(3, i) })
	})
	add("select", cat(i32c(0), loadV(atX), loadV(atY), i32c(0), []byte{0x28, 2}, leb(atScalar), []byte{0x1b}, storeV(atOut)), func([]byte) v128 {
		if uint32(scalar) != 0 {
			return x
		}
		return y
	})
	// any_true and all_true: as values, and as the conditions of an if and
	// of a br_if.
	trues := []struct {
		sub uint32
		f   func(v v128) bool
	}{
		{0x53, func(v v128) bool { return v != v128{} }},
	}
	for s := range 4 {
		trues = append(trues, struct {
			sub uint32
			f   func(v v128) bool
		}{uint32(0x63 + 0x20*s), func(v v128) bool {
			for i := range 16 >> s {
				if v.lane(s, i) == 0 {
					return false
				}
			}
			return true
		}})
	}
	for _, tr := range trues {
		want := func(a, b uint64) func() uint64 {
			return func() uint64 {
				if tr.f(x) {
					return a
				}
				return b
			}
		}
		i32 := []ValType{I32}
		ret(fmt.Sprintf("true-%x", tr.sub), i32, cat(loadV(atX), simd(tr.sub)), want(1, 0))
		ret(fmt.Sprintf("trueif-%x", tr.sub), i32, cat(loadV(atX), simd(tr.sub), if_(byte(I32)), i32c(7), else_, i32c(9), end), want(7, 9))
		ret(fmt.Sprintf("truebr-%x", tr.sub), i32, cat(block(byte(I32)), i32c(5), loadV(atX), simd(tr.sub), brIf(0), []byte{0x1a}, i32c(6), end), want(5, 6))
	}
	for s := range 4 {
		sub := uint32(0x64 + 0x20*s)
		ret(fmt.Sprintf("bitmask-%x", sub), []ValType{I32}, cat(loadV(atX), simd(sub)), func() (r uint64) {
			for i := range 16 >> s {
				r |= uint64(x.lane(s, i)>>(8<<s-1)) << i
			}
			return r
		})
	}
	// More vectors at once than registers: they go to their slots.
	add("spill", func() []byte {
		b := i32c(0)
		for i := range 12 {
			b = cat(b, loadV(atX+16*uint64(i%2)), i64c(int64(i)), simd(0x12), simd(0xce))
		}
		for range 11 {
			b = cat(b, simd(0xd1))
		}
		return cat(b, storeV(atOut))
	}(), func([]byte) v128 {
		var vals [12]v128
		for i := range vals {
			src := x
			if i%2 == 1 {
				src = y
			}
			vals[i] = lanewise(3, func(j int) uint64 { return src.lane(3, j) + uint64(i) })
		}
		acc := vals[11]
		for i := 10; i >= 0; i-- {
			acc = lanewise(3, func(j int) uint64 { return vals[i].lane(3, j) - acc.lane(3, j) })
		}
		return acc
	})
	// A frame of more than 256 bytes of vector locals, the first of them
	// read before it is written, so zero.
	forty := make([]ValType, 40)
	for i := range forty {
		forty[i] = V128
	}
	fns = append(fns, vfn{name: "bigframe", locals: forty, body: cat(loadV(atX), set(39), i32c(0), get(39), get(0), simd(0x50), block(void), end, storeV(atOut)),
		check: outIs(func([]byte) v128 { return x })})
	runVfns(t, fns, prepare, 24)
}
