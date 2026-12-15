//go:build arm64 || amd64

package kernel

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"testing"

	"github.com/adrianliechti/roomette/internal/host"
)

func TestFloatGlobalsWithZeroPages(t *testing.T) {
	const f32, f64 = 0x7fc01234, 0x8000000000000000
	raw := cat([]byte("\x00asm\x01\x00\x00\x00"), section(5, vec([]byte{0, 0})),
		section(6, vec(
			cat([]byte{byte(F32), 0, 0x43}, binary.LittleEndian.AppendUint32(nil, f32), end),
			cat([]byte{byte(F64), 0, 0x44}, binary.LittleEndian.AppendUint64(nil, f64), end))),
		section(7, vec(cat(name("single"), []byte{KindGlobal, 0}), cat(name("double"), []byte{KindGlobal, 1}))))
	before := bytes.Clone(raw)
	mod, err := Decode(raw)
	if !bytes.Equal(raw, before) {
		t.Fatal("Decode modified the module")
	}
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := host.Reserve(8 << 30)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Release(reserved)
	inst, err := Instantiate(mod, Options{Memory: reserved[:0]})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	for name, want := range map[string]uint64{"single": f32, "double": f64} {
		if got, ok := inst.Global(name); !ok || got != want {
			t.Errorf("%s = %#x, want %#x", name, got, want)
		}
	}
}

func TestTruncatedFloatConstants(t *testing.T) {
	for _, op := range []byte{0x43, 0x44} {
		mod, err := Decode(tmod{funcs: []tfunc{{body: []byte{op, 1}}}}.bytes())
		if err != nil {
			t.Fatal(err)
		}
		if inst, err := Instantiate(mod, Options{Memory: make([]byte, pageSize)}); err == nil {
			inst.Close()
			t.Errorf("accepted truncated opcode %#x", op)
		}
	}
}

func TestInstantiationBounds(t *testing.T) {
	mod, err := Decode(tmod{funcs: []tfunc{{name: "empty"}}, data: []byte{0xaa}}.bytes())
	if err != nil {
		t.Fatal(err)
	}
	mem := make([]byte, pageSize)
	mod.Datas = append(mod.Datas, Data{Offset: Const{Op: 0x41, Value: pageSize}, Bytes: []byte{1}})
	if inst, err := Instantiate(mod, Options{Memory: mem}); err == nil {
		inst.Close()
		t.Fatal("accepted data past the last page")
	}
	if mem[16] != 0 {
		t.Fatal("failed instantiation left an earlier segment in memory")
	}
	mod.Datas = nil
	inst, err := Instantiate(mod, Options{Memory: mem, StackSize: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	var trap *Trap
	if _, err := inst.NewTask().Call(0); !errors.As(err, &trap) || trap.Code != trapStack {
		t.Fatalf("short stack: %v", err)
	}
}

func instance(t *testing.T, m tmod, host map[string]HostFunc, hooks map[string]HookFunc) *Instance {
	t.Helper()
	mod, err := Decode(m.bytes())
	if err != nil {
		t.Fatal(err)
	}
	inst, err := Instantiate(mod, Options{
		Memory: make([]byte, pageSize),
		Import: func(_, name string, _ FuncType) HostFunc { return host[name] },
		Hooks:  hooks,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(inst.Close)
	return inst
}

func run(t *testing.T, inst *Instance, name string, args ...uint64) uint64 {
	t.Helper()
	fn, ok := inst.Func(name)
	if !ok {
		t.Fatalf("no function %s", name)
	}
	v, err := inst.NewTask().Call(fn, args...)
	if err != nil {
		t.Fatalf("%s%v: %v", name, args, err)
	}
	return v
}

var operands = []uint64{0, 1, 2, 3, 7, 8, 31, 32, 33, 63, 64, 0xff, 0x100, 0xfff, 0x1000, 0x12345, 0x7fffffff, 0x80000000, 0xffffffff,
	0x100000000, 0x123456789abcdef0, 0x7fffffffffffffff, 0x8000000000000000, 0xfffffffffffffffe, 0xffffffffffffffff, 0xfffffffffffff001, 0xffffff00}

// The arithmetic of two operands, as 64-bit and as 32-bit instructions.
var arith = []struct {
	name string
	f64  func(a, b uint64) (uint64, bool)
}{
	{"add", func(a, b uint64) (uint64, bool) { return a + b, true }},
	{"sub", func(a, b uint64) (uint64, bool) { return a - b, true }},
	{"mul", func(a, b uint64) (uint64, bool) { return a * b, true }},
	{"div_s", func(a, b uint64) (uint64, bool) {
		if b == 0 || int64(a) == -1<<63 && int64(b) == -1 {
			return 0, false
		}
		return uint64(int64(a) / int64(b)), true
	}},
	{"div_u", func(a, b uint64) (uint64, bool) {
		if b == 0 {
			return 0, false
		}
		return a / b, true
	}},
	{"rem_s", func(a, b uint64) (uint64, bool) {
		if b == 0 {
			return 0, false
		}
		if int64(b) == -1 {
			return 0, true
		}
		return uint64(int64(a) % int64(b)), true
	}},
	{"rem_u", func(a, b uint64) (uint64, bool) {
		if b == 0 {
			return 0, false
		}
		return a % b, true
	}},
	{"and", func(a, b uint64) (uint64, bool) { return a & b, true }},
	{"or", func(a, b uint64) (uint64, bool) { return a | b, true }},
	{"xor", func(a, b uint64) (uint64, bool) { return a ^ b, true }},
	{"shl", func(a, b uint64) (uint64, bool) { return a << (b & 63), true }},
	{"shr_s", func(a, b uint64) (uint64, bool) { return uint64(int64(a) >> (b & 63)), true }},
	{"shr_u", func(a, b uint64) (uint64, bool) { return a >> (b & 63), true }},
	{"rotl", func(a, b uint64) (uint64, bool) { return bits.RotateLeft64(a, int(b&63)), true }},
	{"rotr", func(a, b uint64) (uint64, bool) { return bits.RotateLeft64(a, -int(b&63)), true }},
}

// ref32 is the same operation on 32 bits.
func ref32(i int, a, b uint64) (uint64, bool) {
	x, y := uint32(a), uint32(b)
	switch arith[i].name {
	case "add":
		return uint64(x + y), true
	case "sub":
		return uint64(x - y), true
	case "mul":
		return uint64(x * y), true
	case "div_s":
		if y == 0 || int32(x) == -1<<31 && int32(y) == -1 {
			return 0, false
		}
		return uint64(uint32(int32(x) / int32(y))), true
	case "div_u":
		if y == 0 {
			return 0, false
		}
		return uint64(x / y), true
	case "rem_s":
		if y == 0 {
			return 0, false
		}
		if int32(y) == -1 {
			return 0, true
		}
		return uint64(uint32(int32(x) % int32(y))), true
	case "rem_u":
		if y == 0 {
			return 0, false
		}
		return uint64(x % y), true
	case "and":
		return uint64(x & y), true
	case "or":
		return uint64(x | y), true
	case "xor":
		return uint64(x ^ y), true
	case "shl":
		return uint64(x << (y & 31)), true
	case "shr_s":
		return uint64(uint32(int32(x) >> (y & 31))), true
	case "shr_u":
		return uint64(x >> (y & 31)), true
	case "rotl":
		return uint64(bits.RotateLeft32(x, int(y&31))), true
	}
	return uint64(bits.RotateLeft32(x, -int(y&31))), true
}

func TestArithmetic(t *testing.T) {
	var m tmod
	for i, op := range arith {
		for w, typ := range []ValType{I32, I64} {
			code := byte(0x6a + i + 0x12*w)
			m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("%s.%d", op.name, w), params: []ValType{typ, typ}, results: []ValType{typ},
				body: cat(get(0), get(1), []byte{code})})
			// The same with the result kept in a local, and with a constant.
			m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("%s.%d.local", op.name, w), params: []ValType{typ, typ}, results: []ValType{typ},
				body: cat(loop(void), get(0), get(1), []byte{code}, set(0), get(0), get(1), []byte{0x1a, 0x1a}, end, get(0))})
			for k, b := range operands {
				c := i64c(int64(b))
				if typ == I32 {
					c = i32c(int32(b))
				}
				m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("%s.%d.%d", op.name, w, k), params: []ValType{typ}, results: []ValType{typ},
					body: cat(get(0), c, []byte{code})})
			}
		}
	}
	inst := instance(t, m, nil, nil)
	task := inst.NewTask()
	for i, op := range arith {
		for w := range 2 {
			for _, a := range operands {
				for k, b := range operands {
					want, ok := op.f64(a, b)
					mask := ^uint64(0)
					if w == 0 {
						want, ok = ref32(i, a, b)
						mask = 0xffffffff
					}
					for _, name := range []string{fmt.Sprintf("%s.%d", op.name, w), fmt.Sprintf("%s.%d.local", op.name, w), fmt.Sprintf("%s.%d.%d", op.name, w, k)} {
						fn, _ := inst.Func(name)
						got, err := task.Call(fn, a&mask, b&mask)
						switch {
						case !ok && err == nil:
							t.Errorf("%s(%#x, %#x) = %#x, want a trap", name, a, b, got)
						case ok && err != nil:
							t.Errorf("%s(%#x, %#x): %v", name, a, b, err)
						case ok && got&mask != want:
							t.Errorf("%s(%#x, %#x) = %#x, want %#x", name, a, b, got&mask, want)
						case ok && cleanI32 && w == 0 && got>>32 != 0:
							t.Errorf("%s(%#x, %#x) = %#x: 32 bits with more above them", name, a, b, got)
						}
					}
				}
			}
		}
	}
}

func TestComparisons(t *testing.T) {
	refs := []func(a, b uint64) bool{
		func(a, b uint64) bool { return a == b }, func(a, b uint64) bool { return a != b },
		func(a, b uint64) bool { return int64(a) < int64(b) }, func(a, b uint64) bool { return a < b },
		func(a, b uint64) bool { return int64(a) > int64(b) }, func(a, b uint64) bool { return a > b },
		func(a, b uint64) bool { return int64(a) <= int64(b) }, func(a, b uint64) bool { return a <= b },
		func(a, b uint64) bool { return int64(a) >= int64(b) }, func(a, b uint64) bool { return a >= b },
	}
	var m tmod
	for i := range refs {
		for w, typ := range []ValType{I32, I64} {
			code := byte(0x46 + i + 0x0b*w)
			m.funcs = append(m.funcs,
				tfunc{name: fmt.Sprintf("v%d.%d", i, w), params: []ValType{typ, typ}, results: []ValType{I32}, body: cat(get(0), get(1), []byte{code})},
				// As the condition of a branch and of an if.
				tfunc{name: fmt.Sprintf("b%d.%d", i, w), params: []ValType{typ, typ}, results: []ValType{I32},
					body: cat(block(void), get(0), get(1), []byte{code}, brIf(0), i32c(0), []byte{0x0f}, end, i32c(1))},
				tfunc{name: fmt.Sprintf("i%d.%d", i, w), params: []ValType{typ, typ}, results: []ValType{I32},
					body: cat(get(0), get(1), []byte{code}, if_(byte(I32)), i32c(1), else_, i32c(0), end)})
			for k, b := range operands {
				c := i64c(int64(b))
				if typ == I32 {
					c = i32c(int32(b))
				}
				m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("k%d.%d.%d", i, w, k), params: []ValType{typ}, results: []ValType{I32}, body: cat(get(0), c, []byte{code})})
			}
		}
	}
	inst := instance(t, m, nil, nil)
	task := inst.NewTask()
	for i, ref := range refs {
		for w := range 2 {
			for _, a := range operands {
				for k, b := range operands {
					x, y := a, b
					if w == 0 {
						x, y = uint64(int64(int32(a))), uint64(int64(int32(b)))
					}
					want := uint64(0)
					if ref(x, y) {
						want = 1
					}
					for _, name := range []string{fmt.Sprintf("v%d.%d", i, w), fmt.Sprintf("b%d.%d", i, w), fmt.Sprintf("i%d.%d", i, w), fmt.Sprintf("k%d.%d.%d", i, w, k)} {
						fn, _ := inst.Func(name)
						arg := []uint64{a, b}
						if w == 0 {
							arg = []uint64{a & 0xffffffff, b & 0xffffffff}
						}
						if got, err := task.Call(fn, arg...); err != nil || got&0xffffffff != want {
							t.Errorf("%s(%#x, %#x) = %#x, %v, want %#x", name, a, b, got, err, want)
						}
					}
				}
			}
		}
	}
}

func TestUnary(t *testing.T) {
	cases := []struct {
		code     byte
		from, to ValType
		f        func(a uint64) uint64
	}{
		{0x45, I32, I32, func(a uint64) uint64 { return b2u(uint32(a) == 0) }},
		{0x50, I64, I32, func(a uint64) uint64 { return b2u(a == 0) }},
		{0x67, I32, I32, func(a uint64) uint64 { return uint64(bits.LeadingZeros32(uint32(a))) }},
		{0x68, I32, I32, func(a uint64) uint64 { return uint64(bits.TrailingZeros32(uint32(a))) }},
		{0x69, I32, I32, func(a uint64) uint64 { return uint64(bits.OnesCount32(uint32(a))) }},
		{0x79, I64, I64, func(a uint64) uint64 { return uint64(bits.LeadingZeros64(a)) }},
		{0x7a, I64, I64, func(a uint64) uint64 { return uint64(bits.TrailingZeros64(a)) }},
		{0x7b, I64, I64, func(a uint64) uint64 { return uint64(bits.OnesCount64(a)) }},
		{0xa7, I64, I32, func(a uint64) uint64 { return uint64(uint32(a)) }},
		{0xac, I32, I64, func(a uint64) uint64 { return uint64(int64(int32(a))) }},
		{0xad, I32, I64, func(a uint64) uint64 { return uint64(uint32(a)) }},
		{0xc0, I32, I32, func(a uint64) uint64 { return uint64(uint32(int8(a))) }},
		{0xc1, I32, I32, func(a uint64) uint64 { return uint64(uint32(int16(a))) }},
		{0xc2, I64, I64, func(a uint64) uint64 { return uint64(int64(int8(a))) }},
		{0xc3, I64, I64, func(a uint64) uint64 { return uint64(int64(int16(a))) }},
		{0xc4, I64, I64, func(a uint64) uint64 { return uint64(int64(int32(a))) }},
	}
	var m tmod
	for _, c := range cases {
		m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("u%x", c.code), params: []ValType{c.from}, results: []ValType{c.to}, body: cat(get(0), []byte{c.code})})
		// The 32 bits of a 64-bit value that was never anything else.
		if c.from == I32 {
			m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("w%x", c.code), params: []ValType{I64}, results: []ValType{c.to}, body: cat(get(0), []byte{0xa7, c.code})})
		}
	}
	inst := instance(t, m, nil, nil)
	task := inst.NewTask()
	for _, c := range cases {
		for _, a := range operands {
			want := c.f(a)
			names := []string{fmt.Sprintf("u%x", c.code)}
			arg := a
			if c.from == I32 {
				names, arg = append(names, fmt.Sprintf("w%x", c.code)), a&0xffffffff
			}
			for i, name := range names {
				fn, _ := inst.Func(name)
				if i == 1 {
					arg = a
				}
				got, err := task.Call(fn, arg)
				if c.to == I32 {
					if cleanI32 && got>>32 != 0 {
						t.Errorf("%s(%#x) = %#x: 32 bits with more above them", name, a, got)
					}
					got &= 0xffffffff
				}
				if err != nil || got != want {
					t.Errorf("%s(%#x) = %#x, %v, want %#x", name, a, got, err, want)
				}
			}
		}
	}
}

func b2u(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

func TestControl(t *testing.T) {
	i64 := []ValType{I64}
	m := tmod{funcs: []tfunc{
		// The sum of 1 to n.
		{name: "sum", params: i64, results: i64, locals: i64, body: cat(
			block(void), loop(void), get(0), []byte{0x50}, brIf(1),
			get(1), get(0), []byte{0x7c}, set(1), get(0), i64c(1), []byte{0x7d}, set(0), br(0), end, end, get(1))},
		{name: "fib", params: i64, results: i64, body: cat(
			get(0), i64c(2), []byte{0x54}, if_(byte(I64)), get(0), else_,
			get(0), i64c(1), []byte{0x7d}, call(1), get(0), i64c(2), []byte{0x7d}, call(1), []byte{0x7c}, end)},
		// A switch: 10, 20, 30, and 99 for everything else.
		{name: "switch", params: []ValType{I32}, results: i64, body: cat(
			block(void), block(void), block(void), block(void), get(0), []byte{0x0e, 3, 0, 1, 2, 3}, end,
			i64c(10), []byte{0x0f}, end, i64c(20), []byte{0x0f}, end, i64c(30), []byte{0x0f}, end, i64c(99))},
		// A block that a branch leaves with a value, under other values.
		{name: "value", params: i64, results: i64, body: cat(
			i64c(1000), block(byte(I64)), get(0), get(0), i64c(5), []byte{0x54}, brIf(0), []byte{0x1a}, i64c(7), end, []byte{0x7c})},
		{name: "select", params: []ValType{I64, I64, I32}, results: i64, body: cat(get(0), get(1), get(2), []byte{0x1b})},
		// More values than registers, kept over a call.
		{name: "deep", params: i64, results: i64, body: func() []byte {
			var b []byte
			for i := range 24 {
				b = cat(b, get(0), i64c(int64(i)), []byte{0x7c})
			}
			b = cat(b, get(0), call(1))
			for range 24 {
				b = append(b, 0x7c)
			}
			return b
		}()},
		{name: "many", params: []ValType{I64, I64, I64, I64, I64, I64, I64, I64, I64, I64, I64, I64, I64, I64}, results: i64, body: func() []byte {
			b := get(0)
			for i := 1; i < 14; i++ {
				b = cat(b, i64c(3), []byte{0x7e}, get(uint64(i)), []byte{0x7c})
			}
			return b
		}()},
		{name: "callmany", params: i64, results: i64, body: func() []byte {
			var b []byte
			for i := range 14 {
				b = cat(b, get(0), i64c(int64(i)), []byte{0x7c})
			}
			return cat(b, call(6))
		}()},
		// Locals swapped through each other, and one with no register.
		{name: "swap", params: []ValType{I64, I64}, results: i64, locals: []ValType{I64, I64, I64, I64, I64, I64, I64, I64, I64},
			body: cat(get(0), get(1), set(0), set(1), get(0), tee(10), i64c(16), []byte{0x86}, get(1), []byte{0x84}, get(10), []byte{0x85})},
	}}
	inst := instance(t, m, nil, nil)
	fib := func(n uint64) uint64 {
		a, b := uint64(0), uint64(1)
		for range n {
			a, b = b, a+b
		}
		return a
	}
	many := func(a uint64) uint64 {
		v := a
		for i := 1; i < 14; i++ {
			v = v*3 + a + uint64(i)
		}
		return v
	}
	deep := uint64(0)
	for i := range 24 {
		deep += 7 + uint64(i)
	}
	for _, c := range []struct {
		name string
		args []uint64
		want uint64
	}{
		{"sum", []uint64{100}, 5050}, {"sum", []uint64{0}, 0}, {"fib", []uint64{20}, fib(20)},
		{"switch", []uint64{0}, 10}, {"switch", []uint64{1}, 20}, {"switch", []uint64{2}, 30}, {"switch", []uint64{3}, 99}, {"switch", []uint64{0xffffffff}, 99},
		{"value", []uint64{3}, 1003}, {"value", []uint64{9}, 1007},
		{"select", []uint64{11, 22, 1}, 11}, {"select", []uint64{11, 22, 0}, 22},
		{"deep", []uint64{7}, deep + fib(7)},
		{"callmany", []uint64{2}, many(2)},
		{"swap", []uint64{0x1234, 0xabcd}, 0xabcd<<16 | 0x1234 ^ 0xabcd},
	} {
		if got := run(t, inst, c.name, c.args...); got != c.want {
			t.Errorf("%s%v = %#x, want %#x", c.name, c.args, got, c.want)
		}
	}
}

func TestMemory(t *testing.T) {
	i32, i64 := []ValType{I32}, []ValType{I64}
	var m tmod
	m.data = []byte{0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88}
	loads := map[byte]func(v uint64) uint64{
		0x28: func(v uint64) uint64 { return uint64(uint32(v)) }, 0x29: func(v uint64) uint64 { return v },
		0x2c: func(v uint64) uint64 { return uint64(uint32(int8(v))) }, 0x2d: func(v uint64) uint64 { return uint64(uint8(v)) },
		0x2e: func(v uint64) uint64 { return uint64(uint32(int16(v))) }, 0x2f: func(v uint64) uint64 { return uint64(uint16(v)) },
		0x30: func(v uint64) uint64 { return uint64(int64(int8(v))) }, 0x31: func(v uint64) uint64 { return uint64(uint8(v)) },
		0x32: func(v uint64) uint64 { return uint64(int64(int16(v))) }, 0x33: func(v uint64) uint64 { return uint64(uint16(v)) },
		0x34: func(v uint64) uint64 { return uint64(int64(int32(v))) }, 0x35: func(v uint64) uint64 { return uint64(uint32(v)) },
	}
	for op := range loads {
		res := i64
		if op < 0x30 && op != 0x29 {
			res = i32
		}
		m.funcs = append(m.funcs,
			tfunc{name: fmt.Sprintf("l%x", op), params: i32, results: res, body: cat(get(0), mem(op, 0))},
			tfunc{name: fmt.Sprintf("o%x", op), params: i32, results: res, body: cat(get(0), mem(op, 9))},
			// An offset that takes more than one instruction to add.
			tfunc{name: fmt.Sprintf("f%x", op), params: i32, results: res, body: cat(get(0), mem(op, 0x1234))})
	}
	stores := map[byte]int{0x36: 4, 0x37: 8, 0x3a: 1, 0x3b: 2, 0x3c: 1, 0x3d: 2, 0x3e: 4}
	for op := range stores {
		typ := I64
		if op == 0x36 || op == 0x3a || op == 0x3b {
			typ = I32
		}
		m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("s%x", op), params: []ValType{I32, typ}, body: cat(get(0), get(1), mem(op, 3))})
	}
	m.funcs = append(m.funcs,
		tfunc{name: "copy", params: []ValType{I32, I32, I32}, body: cat(get(0), get(1), get(2), []byte{0xfc, 10, 0, 0})},
		tfunc{name: "fill", params: []ValType{I32, I32, I32}, body: cat(get(0), get(1), get(2), []byte{0xfc, 11, 0})},
		tfunc{name: "size", results: i32, body: []byte{0x3f, 0}},
		tfunc{name: "grow", params: i32, results: i32, body: cat(get(0), []byte{0x40, 0})})
	inst := instance(t, m, nil, nil)
	data := inst.mem
	word := uint64(0x8786858483828180)
	for op, ref := range loads {
		mask := ^uint64(0)
		if op < 0x30 && op != 0x29 {
			mask = 0xffffffff
		}
		if got := run(t, inst, fmt.Sprintf("l%x", op), 16) & mask; got != ref(word) {
			t.Errorf("load %#x = %#x, want %#x", op, got, ref(word))
		}
		if got := run(t, inst, fmt.Sprintf("o%x", op), 8) & mask; got != ref(word>>8|0x88<<56) {
			t.Errorf("load %#x with an offset = %#x, want %#x", op, got, ref(word>>8|0x88<<56))
		}
		copy(data[0x2000:], data[16:25])
		if got := run(t, inst, fmt.Sprintf("f%x", op), 0x2000-0x1234) & mask; got != ref(word) {
			t.Errorf("load %#x with a large offset = %#x, want %#x", op, got, ref(word))
		}
	}
	for op, n := range stores {
		clear(data[64:128])
		value := uint64(0x1122334455667788)
		run(t, inst, fmt.Sprintf("s%x", op), 64, value)
		for i := range 16 {
			want := byte(0)
			if i >= 3 && i < 3+n {
				want = byte(value >> (8 * (i - 3)))
			}
			if data[64+i] != want {
				t.Errorf("store %#x: byte %d is %#x, want %#x", op, i, data[64+i], want)
			}
		}
	}
	for _, c := range [][3]int{{200, 100, 0}, {200, 100, 1}, {200, 100, 37}, {100, 108, 50}, {108, 100, 50}, {100, 101, 33}, {101, 100, 33}, {300, 300, 20}} {
		for i := range 512 {
			data[i] = byte(i * 7)
		}
		want := append([]byte{}, data[:512]...)
		copy(want[c[0]:], want[c[1]:c[1]+c[2]])
		run(t, inst, "copy", uint64(c[0]), uint64(c[1]), uint64(c[2]))
		if string(data[:512]) != string(want) {
			t.Errorf("copy%v is wrong", c)
		}
	}
	for _, n := range []int{0, 1, 15, 16, 17, 100} {
		clear(data[:512])
		run(t, inst, "fill", 50, 0x1ab, uint64(n))
		for i := range 512 {
			want := byte(0)
			if i >= 50 && i < 50+n {
				want = 0xab
			}
			if data[i] != want {
				t.Fatalf("fill of %d: byte %d is %#x", n, i, data[i])
			}
		}
	}
	if got := run(t, inst, "size") & 0xffffffff; got != 1 {
		t.Errorf("memory.size = %d", got)
	}
	if got := run(t, inst, "grow", 0) & 0xffffffff; got != 1 {
		t.Errorf("memory.grow(0) = %d", got)
	}
	if got := run(t, inst, "grow", 1) & 0xffffffff; got != 0xffffffff {
		t.Errorf("memory.grow(1) = %#x", got)
	}
	fn, _ := inst.Func("copy")
	var trap *Trap
	if _, err := inst.NewTask().Call(fn, pageSize-8, 0, 16); !errors.As(err, &trap) || trap.Code != trapMemory {
		t.Errorf("a copy past the end: %v", err)
	}
}

// A memory of 64-bit addresses. Up to 4 GiB of it an address is its 32
// bits; of more, the bits that the size takes. Sizes and the index into the
// table are 64 bits wide too.
func TestMemory64(t *testing.T) {
	const gib = 1 << 30
	i64 := []ValType{I64}
	m := tmod{is64: true, data: []byte{1}, funcs: []tfunc{
		{name: "seven", results: i64, body: i64c(7)},
		{name: "indirect", params: i64, results: i64, body: cat(get(0), []byte{0x11, 0, 0})},
		{name: "load", params: i64, results: i64, body: cat(get(0), mem(0x29, 0))},
		// An offset that no instruction adds at once.
		{name: "far", params: i64, results: i64, body: cat(get(0), mem(0x29, 2*gib+8))},
		{name: "byte", params: i64, results: i64, body: cat(get(0), mem(0x31, 5))},
		{name: "store", params: []ValType{I64, I64}, body: cat(get(0), get(1), mem(0x37, 3))},
		{name: "copy", params: []ValType{I64, I64, I64}, body: cat(get(0), get(1), get(2), []byte{0xfc, 10, 0, 0})},
		{name: "fill", params: []ValType{I64, I32, I64}, body: cat(get(0), get(1), get(2), []byte{0xfc, 11, 0})},
		{name: "size", results: i64, body: []byte{0x3f, 0}},
		{name: "grow", params: i64, results: i64, body: cat(get(0), []byte{0x40, 0})},
	}}
	mod, err := Decode(m.bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !mod.Mems[0].Is64 || !mod.Tables[0].Is64 {
		t.Fatalf("memory %+v, table %+v", mod.Mems[0], mod.Tables[0])
	}
	// Twice a memory of more than 4 GiB: the second is the largest that
	// its number of bits addresses.
	for _, size := range []uint64{3 * gib, 5 * gib, 8 * gib} {
		mode := modeOf(mod, size)
		if mode.wide != (size > 4*gib) {
			t.Fatalf("%d GiB: mode %+v", size/gib, mode)
		}
		reserved, err := host.Reserve(mode.reserve())
		if err != nil {
			t.Fatal(err)
		}
		defer host.Release(reserved)
		data := reserved[:size]
		if err := host.Commit(data); err != nil {
			t.Fatal(err)
		}
		if mode.wide {
			if inst, err := Instantiate(mod, Options{Memory: data[:size:size]}); err == nil {
				inst.Close()
				t.Errorf("%d GiB: accepted a memory with nothing reserved after it", size/gib)
			}
		}
		inst, err := Instantiate(mod, Options{Memory: data})
		if err != nil {
			t.Fatal(err)
		}
		defer inst.Close()
		// The highest address is where the memory ends: in the last GiB.
		for _, at := range []uint64{64, 2*gib - 4, size - gib + 100, size - 16} {
			value := 0x1122334455667788 + at
			run(t, inst, "store", at-3, value)
			if got := binary.LittleEndian.Uint64(data[at:]); got != value {
				t.Errorf("%d GiB: store at %#x wrote %#x", size/gib, at, got)
			}
			if got := run(t, inst, "load", at); got != value {
				t.Errorf("%d GiB: load at %#x = %#x", size/gib, at, got)
			}
			if got := run(t, inst, "byte", at-4); got != value>>8&0xff {
				t.Errorf("%d GiB: byte at %#x = %#x", size/gib, at+1, got)
			}
			if at >= 2*gib+8 {
				if got := run(t, inst, "far", at-2*gib-8); got != value {
					t.Errorf("%d GiB: load at %#x with a large offset = %#x", size/gib, at, got)
				}
			}
			// Only the bits of an address that count do.
			counted := uint64(32)
			if mode.wide {
				counted = uint64(mode.maskBits)
			}
			if got := run(t, inst, "load", at|1<<counted|1<<63); got != value {
				t.Errorf("%d GiB: load at %#x and high bits = %#x", size/gib, at, got)
			}
		}
		pages := size / pageSize
		if got := run(t, inst, "size"); got != pages {
			t.Errorf("%d GiB: memory.size = %d", size/gib, got)
		}
		if got := run(t, inst, "grow", 0); got != pages {
			t.Errorf("%d GiB: memory.grow(0) = %d", size/gib, got)
		}
		if got := run(t, inst, "grow", 1<<32); got != math.MaxUint64 {
			t.Errorf("%d GiB: memory.grow(1<<32) = %#x", size/gib, got)
		}
		// Across the place where 32 bits end, if the memory has it.
		at := min(size, 4*gib+8) - 16
		run(t, inst, "fill", at, 0x1ab, 16)
		run(t, inst, "copy", at-100, at-8, 16)
		for i := range uint64(16) {
			want := byte(0xab)
			if i < 8 {
				want = 0
			}
			if data[at+i] != 0xab || data[at-100+i] != want {
				t.Fatalf("%d GiB: after fill and copy at %#x, byte %d is %#x and its copy %#x", size/gib, at, i, data[at+i], data[at-100+i])
			}
		}
		fill, _ := inst.Func("fill")
		for _, c := range [][2]uint64{{size - 8, 16}, {size, 1}, {math.MaxUint64 - 7, 16}, {16, math.MaxUint64}, {1 << 32, 1 << 63}} {
			var trap *Trap
			if _, err := inst.NewTask().Call(fill, c[0], 0, c[1]); !errors.As(err, &trap) || trap.Code != trapMemory {
				t.Errorf("%d GiB: fill of %#x bytes at %#x: %v", size/gib, c[1], c[0], err)
			}
		}
		if _, err := inst.NewTask().Call(fill, size, 0, 0); err != nil {
			t.Errorf("%d GiB: fill of nothing at the end: %v", size/gib, err)
		}
		if got := run(t, inst, "indirect", 1); got != 7 {
			t.Errorf("%d GiB: indirect call = %d", size/gib, got)
		}
		indirect, _ := inst.Func("indirect")
		for _, index := range []uint64{0, uint64(len(m.funcs)) + 1, 1<<32 | 1, 1<<63 | 1} {
			var trap *Trap
			if _, err := inst.NewTask().Call(indirect, index); !errors.As(err, &trap) || trap.Code != trapTable {
				t.Errorf("%d GiB: indirect call of entry %#x: %v", size/gib, index, err)
			}
		}
	}
}

func TestHost(t *testing.T) {
	i64 := []ValType{I64}
	nine := []ValType{I32, I64, I64, I64, I64, I64, I64, I64, I64}
	var seen []uint64
	m := tmod{
		imports: []tfunc{{name: "nine", params: nine, results: i64}, {name: "again", params: i64, results: i64}},
		globals: []uint64{41},
		funcs: []tfunc{
			{name: "callnine", params: i64, results: i64, body: func() []byte {
				b := i32c(-1)
				for i := 1; i < 9; i++ {
					b = cat(b, get(0), i64c(int64(i)), []byte{0x7c})
				}
				return cat(b, call(0), get(0), []byte{0x7c})
			}()},
			{name: "double", params: i64, results: i64, body: cat(get(0), get(0), []byte{0x7c})},
			{name: "reenter", params: i64, results: i64, body: cat(get(0), call(1), i64c(1), []byte{0x7c})},
			{name: "hooked", params: []ValType{I64, I64}, results: i64, body: cat(get(0), get(1), []byte{0x7e})},
			{name: "global", results: i64, body: cat([]byte{0x23, 0}, i64c(1), []byte{0x7c, 0x24, 0, 0x23, 0})},
			// The functions of the table, called by number with the type of double.
			{name: "indirect", params: []ValType{I64, I32}, results: i64, body: cat(get(0), get(1), []byte{0x11, 2, 0})},
			{name: "trap", body: []byte{0x00}},
			{name: "forever", params: i64, results: i64, body: cat(get(0), call(9))},
		},
	}
	var inst *Instance
	host := map[string]HostFunc{
		"nine": func(task *Task, a []uint64) bool {
			seen = append(append(seen[:0], a[:8]...), task.StackArg(0))
			a[0] = 1000
			return false
		},
		"again": func(task *Task, a []uint64) bool {
			fn, _ := inst.Func("double")
			v, err := task.Call(fn, a[0])
			if err != nil {
				t.Error(err)
			}
			a[0] = v
			return false
		},
	}
	answer := false
	hooks := map[string]HookFunc{"hooked": {CanReturn: true, Func: func(_ *Task, a []uint64) bool {
		seen = append(seen[:0], a[0], a[1])
		if answer {
			a[0] = 777
		}
		return answer
	}}}
	inst = instance(t, m, host, hooks)
	if got := run(t, inst, "callnine", 5); got != 1005 {
		t.Errorf("callnine = %d", got)
	}
	if want := []uint64{0xffffffff, 6, 7, 8, 9, 10, 11, 12, 13}; fmt.Sprint(append([]uint64{seen[0] & 0xffffffff}, seen[1:]...)) != fmt.Sprint(want) {
		t.Errorf("the import saw %v, want %v", seen, want)
	}
	if got := run(t, inst, "reenter", 21); got != 43 {
		t.Errorf("reenter = %d", got)
	}
	if got := run(t, inst, "hooked", 6, 7); got != 42 || fmt.Sprint(seen) != "[6 7]" {
		t.Errorf("hooked = %d, the hook saw %v", got, seen)
	}
	answer = true
	if got := run(t, inst, "hooked", 6, 7); got != 777 {
		t.Errorf("hooked with an answer = %d", got)
	}
	if got := run(t, inst, "global"); got != 42 {
		t.Errorf("global = %d", got)
	}
	if v, ok := inst.Global("nothing"); ok {
		t.Errorf("a global that is not exported: %d", v)
	}
	// Table entry 2 is double, 4 has another type, 0 and 100 have nothing.
	if got := run(t, inst, "indirect", 9, 2); got != 18 {
		t.Errorf("indirect = %d", got)
	}
	for name, c := range map[string]struct {
		args []uint64
		code int
	}{"indirect": {[]uint64{9, 4}, trapTable}, "trap": {nil, trapUnreachable}, "forever": {[]uint64{1}, trapStack}} {
		fn, _ := inst.Func(name)
		var trap *Trap
		if _, err := inst.NewTask().Call(fn, c.args...); !errors.As(err, &trap) || trap.Code != c.code {
			t.Errorf("%s: %v, want trap %d", name, err, c.code)
		}
	}
	for _, index := range []uint64{0, 100, 0xffffffff} {
		fn, _ := inst.Func("indirect")
		if _, err := inst.NewTask().Call(fn, 9, index); err == nil {
			t.Errorf("an indirect call of entry %d did not trap", index)
		}
	}
}

// The operands of an instruction in every register that the compiler hands
// out, with other values alive in the ones before: fillers values are
// computed first, and then the operands, or only the second one, so that the
// first is read after it.
func TestRegisters(t *testing.T) {
	values := []uint64{0, 1, 2, 5, 31, 32, 63, 64, 0x12345, 0x7fffffff, 0x80000000, 0xffffffff, 0x123456789abcdef0, 0x8000000000000000, 0xffffffffffffffff}
	const filler = 0x1111111111111111
	var m tmod
	for i, op := range arith {
		for w, typ := range []ValType{I32, I64} {
			code, add := byte(0x6a+i+0x12*w), byte(0x6a+0x12*w)
			zero := cat(i32c(0), []byte{add})
			if typ == I64 {
				zero = cat(i64c(0), []byte{add})
			}
			for fillers := range 4 {
				for lazy := range 2 {
					var b []byte
					for range fillers {
						b = cat(b, get(2), zero)
					}
					b = cat(b, get(0))
					if lazy == 0 {
						b = cat(b, zero)
					}
					b = cat(b, get(1), zero, []byte{code})
					for range fillers {
						b = append(b, add)
					}
					m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("%s.%d.%d.%d", op.name, w, fillers, lazy), params: []ValType{typ, typ, typ}, results: []ValType{typ}, body: b})
				}
			}
		}
	}
	inst := instance(t, m, nil, nil)
	task := inst.NewTask()
	for i, op := range arith {
		for w := range 2 {
			mask := ^uint64(0)
			if w == 0 {
				mask = 0xffffffff
			}
			for _, a := range values {
				for _, b := range values {
					want, ok := op.f64(a, b)
					if w == 0 {
						want, ok = ref32(i, a, b)
					}
					for fillers := range 4 {
						for lazy := range 2 {
							name := fmt.Sprintf("%s.%d.%d.%d", op.name, w, fillers, lazy)
							fn, _ := inst.Func(name)
							got, err := task.Call(fn, a&mask, b&mask, filler&mask)
							switch {
							case !ok && err == nil:
								t.Errorf("%s(%#x, %#x) = %#x, want a trap", name, a, b, got)
							case ok && err != nil:
								t.Errorf("%s(%#x, %#x): %v", name, a, b, err)
							case ok && got&mask != (want+uint64(fillers)*filler)&mask:
								t.Errorf("%s(%#x, %#x) = %#x, want %#x", name, a, b, got&mask, (want+uint64(fillers)*filler)&mask)
							case ok && cleanI32 && w == 0 && got>>32 != 0:
								t.Errorf("%s(%#x, %#x) = %#x: 32 bits with more above them", name, a, b, got)
							}
						}
					}
				}
			}
		}
	}
}

func TestFloat(t *testing.T) {
	i64 := []ValType{I64}
	two := []ValType{I64, I64}
	values := []float64{0, math.Copysign(0, -1), 1, -1, 1.5, 2, 1e10, -3.25, 1e300, math.SmallestNonzeroFloat64, math.Inf(1), math.Inf(-1), math.NaN()}
	type binary struct {
		code byte
		f    func(a, b float64) float64
	}
	bins := []binary{{0, func(a, b float64) float64 { return a + b }}, {1, func(a, b float64) float64 { return a - b }},
		{2, func(a, b float64) float64 { return a * b }}, {3, func(a, b float64) float64 { return a / b }}}
	cmps := []func(a, b float64) bool{
		func(a, b float64) bool { return a == b }, func(a, b float64) bool { return a != b }, func(a, b float64) bool { return a < b },
		func(a, b float64) bool { return a > b }, func(a, b float64) bool { return a <= b }, func(a, b float64) bool { return a >= b }}
	uns := []struct {
		code32, code64 byte
		f              func(a float64) float64
	}{{0x8b, 0x99, math.Abs}, {0x8c, 0x9a, func(a float64) float64 { return -a }}, {0x91, 0x9f, math.Sqrt}}
	// The operands arrive as their bits. With w == 0 they are 32 bits.
	in := func(w, i int) []byte {
		if w == 0 {
			return cat(get(uint64(i)), []byte{0xa7, 0xbe})
		}
		return cat(get(uint64(i)), []byte{0xbf})
	}
	out := func(w int) []byte {
		if w == 0 {
			return []byte{0xbc, 0xad}
		}
		return []byte{0xbd}
	}
	var m tmod
	for w := range 2 {
		for _, b := range bins {
			code := b.code + 0x92 + byte(w)*0x0e
			m.funcs = append(m.funcs,
				tfunc{name: fmt.Sprintf("b%d.%d", b.code, w), params: two, results: i64, body: cat(in(w, 0), in(w, 1), []byte{code}, out(w))},
				// With the operands the other way round on the stack, and the same one twice.
				tfunc{name: fmt.Sprintf("r%d.%d", b.code, w), params: two, results: i64, body: cat(in(w, 1), in(w, 0), []byte{code}, in(w, 1), []byte{0x1a}, out(w))},
				tfunc{name: fmt.Sprintf("s%d.%d", b.code, w), params: two, results: i64, locals: []ValType{[]ValType{F32, F64}[w]},
					body: cat(in(w, 0), set(2), get(2), get(2), []byte{code}, out(w))})
		}
		for i := range cmps {
			code := byte(0x5b + i + 6*w)
			m.funcs = append(m.funcs,
				tfunc{name: fmt.Sprintf("c%d.%d", i, w), params: two, results: []ValType{I32}, body: cat(in(w, 0), in(w, 1), []byte{code})},
				tfunc{name: fmt.Sprintf("j%d.%d", i, w), params: two, results: []ValType{I32},
					body: cat(block(void), in(w, 0), in(w, 1), []byte{code}, brIf(0), i32c(0), []byte{0x0f}, end, i32c(1))},
				tfunc{name: fmt.Sprintf("i%d.%d", i, w), params: two, results: []ValType{I32},
					body: cat(in(w, 0), in(w, 1), []byte{code}, if_(byte(I32)), i32c(1), else_, i32c(0), end)})
		}
		for i, u := range uns {
			code := u.code32
			if w == 1 {
				code = u.code64
			}
			m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("u%d.%d", i, w), params: i64, results: i64, body: cat(in(w, 0), []byte{code}, out(w))})
		}
	}
	first := uint64(len(m.funcs))
	m.funcs = append(m.funcs,
		// A function of floating-point parameters, more of them than
		// registers, and its caller.
		tfunc{name: "mix", params: []ValType{F64, I64, F64, F64, F32, F64, F64, F64, F64, F64, F64}, results: []ValType{F64},
			body: cat(get(0), get(2), []byte{0xa1}, get(10), []byte{0xa0}, get(4), []byte{0xbb, 0xa0}, get(1), []byte{0xbf, 0xa0})},
		tfunc{name: "callmix", params: two, results: i64, body: func() []byte {
			b := cat(in(1, 0), get(1), in(1, 1), in(1, 0), in(1, 1), []byte{0xb6})
			for range 6 {
				b = cat(b, in(1, 1))
			}
			return cat(b, call(first), out(1))
		}()},
		tfunc{name: "select", params: []ValType{I64, I64, I32}, results: i64, body: cat(in(1, 0), in(1, 1), get(2), []byte{0x1b}, out(1))},
		tfunc{name: "demote", params: i64, results: i64, body: cat(in(1, 0), []byte{0xb6}, out(0))},
		tfunc{name: "promote", params: i64, results: i64, body: cat(in(0, 0), []byte{0xbb}, out(1))},
		tfunc{name: "const", results: i64, body: cat([]byte{0x44}, binary64(2.5), []byte{0x43}, binary32(0.5), []byte{0xbb, 0xa0}, out(1))})
	inst := instance(t, m, nil, nil)
	task := inst.NewTask()
	call := func(name string, args ...uint64) uint64 {
		t.Helper()
		fn, ok := inst.Func(name)
		if !ok {
			t.Fatalf("no function %s", name)
		}
		v, err := task.Call(fn, args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return v
	}
	// bits and back, as 32 or 64 bits.
	enc := func(w int, v float64) uint64 {
		if w == 0 {
			return uint64(math.Float32bits(float32(v)))
		}
		return math.Float64bits(v)
	}
	dec := func(w int, v uint64) float64 {
		if w == 0 {
			return float64(math.Float32frombits(uint32(v)))
		}
		return math.Float64frombits(v)
	}
	same := func(a, b float64) bool {
		return math.IsNaN(a) && math.IsNaN(b) || math.Float64bits(a) == math.Float64bits(b)
	}
	for w := range 2 {
		round := func(v float64) float64 { return dec(w, enc(w, v)) }
		for _, a := range values {
			for _, b := range values {
				x, y := round(a), round(b)
				for _, op := range bins {
					want := round(op.f(x, y))
					if got := dec(w, call(fmt.Sprintf("b%d.%d", op.code, w), enc(w, a), enc(w, b))); !same(got, want) {
						t.Errorf("b%d.%d(%v, %v) = %v, want %v", op.code, w, x, y, got, want)
					}
					if got := dec(w, call(fmt.Sprintf("r%d.%d", op.code, w), enc(w, b), enc(w, a))); !same(got, want) {
						t.Errorf("r%d.%d(%v, %v) = %v, want %v", op.code, w, x, y, got, want)
					}
					if got, want := dec(w, call(fmt.Sprintf("s%d.%d", op.code, w), enc(w, a), 0)), round(op.f(x, x)); !same(got, want) {
						t.Errorf("s%d.%d(%v) = %v, want %v", op.code, w, x, got, want)
					}
				}
				for i, cmp := range cmps {
					for _, kind := range "cji" {
						name := fmt.Sprintf("%c%d.%d", kind, i, w)
						if got := call(name, enc(w, a), enc(w, b)); got != b2u(cmp(x, y)) {
							t.Errorf("%s(%v, %v) = %#x, want %v", name, x, y, got, cmp(x, y))
						}
					}
				}
			}
			for i, u := range uns {
				x := round(a)
				if got, want := dec(w, call(fmt.Sprintf("u%d.%d", i, w), enc(w, a))), round(u.f(x)); !same(got, want) {
					t.Errorf("u%d.%d(%v) = %v, want %v", i, w, x, got, want)
				}
			}
		}
	}
	// mix(a, bits of b, b, a, float32(b), b...) = a - b + b + float32(b) + b
	a, b := 100.25, 3.5
	if got := math.Float64frombits(call("callmix", math.Float64bits(a), math.Float64bits(b))); got != a-b+b+b+b {
		t.Errorf("callmix = %v, want %v", got, a-b+b+b+b)
	}
	for cond, want := range []float64{b, a} {
		if got := math.Float64frombits(call("select", math.Float64bits(a), math.Float64bits(b), uint64(cond))); got != want {
			t.Errorf("select(%d) = %v, want %v", cond, got, want)
		}
	}
	if got := math.Float32frombits(uint32(call("demote", math.Float64bits(1.1)))); got != float32(1.1) {
		t.Errorf("demote = %v", got)
	}
	if got := math.Float64frombits(call("promote", uint64(math.Float32bits(1.1)))); got != float64(float32(1.1)) {
		t.Errorf("promote = %v", got)
	}
	if got := math.Float64frombits(call("const")); got != 3 {
		t.Errorf("const = %v", got)
	}
}

func binary64(v float64) []byte { return binary.LittleEndian.AppendUint64(nil, math.Float64bits(v)) }
func binary32(v float32) []byte { return binary.LittleEndian.AppendUint32(nil, math.Float32bits(v)) }

// A hook sees the arguments of its function wherever they arrived.
func TestHookArguments(t *testing.T) {
	ten := []ValType{I64, I64, I64, I64, I64, I64, I64, I64, I64, I64}
	var seen []uint64
	m := tmod{funcs: []tfunc{
		{name: "ten", params: ten, results: []ValType{I64}, body: cat(get(9), get(3), []byte{0x7c}, get(8), []byte{0x7c})},
		{name: "callten", params: []ValType{I64}, results: []ValType{I64}, body: func() []byte {
			var b []byte
			for i := range 10 {
				b = cat(b, get(0), i64c(int64(i)), []byte{0x7c})
			}
			return cat(b, call(0), get(0), []byte{0x7c})
		}()},
	}}
	answer := false
	inst := instance(t, m, nil, map[string]HookFunc{"ten": {CanReturn: true, Func: func(task *Task, a []uint64) bool {
		seen = append(append(seen[:0], a[:8]...), task.StackArg(0), task.StackArg(1))
		a[0] = 5
		return answer
	}}})
	if got := run(t, inst, "callten", 100); got != 109+103+108+100 {
		t.Errorf("callten = %d", got)
	}
	if fmt.Sprint(seen) != "[100 101 102 103 104 105 106 107 108 109]" {
		t.Errorf("the hook saw %v", seen)
	}
	answer = true
	if got := run(t, inst, "callten", 100); got != 105 {
		t.Errorf("callten with an answer = %d", got)
	}
}

// A hook with a condition is asked only when the condition holds.
func TestHookCondition(t *testing.T) {
	two := []ValType{I32, I64, I32}
	m := tmod{funcs: []tfunc{
		{name: "wide", params: two, results: []ValType{I64}, body: cat(get(1), i64c(1), []byte{0x7c})},
		{name: "narrow", params: two, results: []ValType{I64}, body: cat(get(1), i64c(2), []byte{0x7c})},
	}}
	asked := 0
	hook := func(_ *Task, a []uint64) bool {
		asked++
		a[0] = 7
		return true
	}
	inst := instance(t, m, nil, map[string]HookFunc{
		"wide":   {CanReturn: true, Func: hook, Arg: 1, AtLeast: 0x100000000},
		"narrow": {CanReturn: true, Func: hook, Arg: 2, AtLeast: 128},
	})
	for _, c := range []struct {
		name       string
		arg1, arg2 uint64
		want       uint64
		asks       int
	}{
		{"wide", 5, 0, 6, 0}, {"wide", 0xffffffff, 0, 0x100000000, 0}, {"wide", 0x100000000, 0, 7, 1}, {"wide", ^uint64(0), 0, 7, 1},
		{"narrow", 5, 0, 7, 0}, {"narrow", 5, 127, 7, 0}, {"narrow", 5, 128, 7, 1}, {"narrow", 5, 0xffffffff, 7, 1},
	} {
		asked = 0
		if got := run(t, inst, c.name, 1, c.arg1, c.arg2); got != c.want || asked != c.asks {
			t.Errorf("%s(%#x, %#x) = %#x after %d questions, want %#x after %d", c.name, c.arg1, c.arg2, got, asked, c.want, c.asks)
		}
	}
}

// Tasks that hand control to each other from an import, as the threads of a
// kernel do: each adds its number to a sum in memory and switches to the
// next, three times around.
func TestSwitch(t *testing.T) {
	i64 := []ValType{I64}
	m := tmod{
		imports: []tfunc{{name: "next", params: i64, results: i64}},
		funcs: []tfunc{
			// work(id): three times { [0] += id; id = next(id) }, then return [0].
			{name: "work", params: i64, results: i64, locals: i64, body: cat(
				loop(void),
				i32c(0), i32c(0), mem(0x29, 0), get(0), []byte{0x7c}, mem(0x37, 0),
				get(0), call(0), []byte{0x1a},
				get(1), i64c(1), []byte{0x7c}, tee(1), i64c(3), []byte{0x54}, brIf(0), end,
				i32c(0), mem(0x29, 0))},
		},
	}
	var inst *Instance
	var tasks []*Task
	var order []uint64
	inst = instance(t, m, map[string]HostFunc{"next": func(task *Task, a []uint64) bool {
		id := a[0]
		order = append(order, id)
		task.Switch(tasks[(id+1)%uint64(len(tasks))], 100+id)
		a[0] = 0
		return false
	}}, nil)
	work, _ := inst.Func("work")
	for i := range 3 {
		task := inst.NewTask()
		if err := task.Go(work, uint64(i)); err != nil {
			t.Fatal(err)
		}
		tasks = append(tasks, task)
	}
	got, err := inst.Run(tasks[0])
	// Task 0 is the first to finish its third round: by then every task
	// has added its number three times.
	if err != nil || got != 3*(0+1+2) {
		t.Errorf("Run = %d, %v", got, err)
	}
	if fmt.Sprint(order) != "[0 1 2 0 1 2 0 1 2]" {
		t.Errorf("the tasks ran in the order %v", order)
	}
	// A task starts over on the stack it has.
	if err := tasks[1].Go(work, 5); err != nil {
		t.Fatal(err)
	}
	tasks = tasks[1:2]
	inst.mem[0] = 0
	if got, err := inst.Run(tasks[0]); err != nil || got != 15 {
		t.Errorf("Run after Go = %d, %v", got, err)
	}
}

// A comparison whose outcome a select takes, without a 0 or 1 in between:
// every condition, of integers at their edges and of floats with NaN and
// infinities, and with the result going into a local that is an operand.
func TestCompareSelect(t *testing.T) {
	var m tmod
	// i64 comparisons 0x51..0x5a on params 0,1; select params 2,3 (i64)
	for op := byte(0x51); op <= 0x5a; op++ {
		m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("i64.%x", op), params: []ValType{I64, I64, I64, I64}, results: []ValType{I64},
			body: cat(get(2), get(3), get(0), get(1), []byte{op, 0x1b})})
		// with the result into a local that is an operand
		m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("i64l.%x", op), params: []ValType{I64, I64, I64, I64}, results: []ValType{I64},
			body: cat(loop(void), get(2), get(3), get(0), get(1), []byte{op, 0x1b}, set(2), get(2), get(3), get(2), get(3), []byte{0x1a, 0x1a, 0x1a, 0x1a}, end, get(2))})
	}
	// f64 comparisons 0x61..0x66, selecting f64 params 2,3
	for op := byte(0x61); op <= 0x66; op++ {
		f := func(i uint64) []byte { return cat(get(i), []byte{0xbf}) }
		m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("f64.%x", op), params: []ValType{I64, I64, I64, I64}, results: []ValType{I64},
			body: cat(f(2), f(3), f(0), f(1), []byte{op, 0x1b, 0xbd})})
		m.funcs = append(m.funcs, tfunc{name: fmt.Sprintf("f64i.%x", op), params: []ValType{I64, I64, I64, I64}, results: []ValType{I64},
			body: cat(get(2), get(3), f(0), f(1), []byte{op, 0x1b})})
	}
	inst := instance(t, m, nil, nil)
	task := inst.NewTask()
	ints := []uint64{0, 1, 5, 0x7fffffffffffffff, 0x8000000000000000, 0xffffffffffffffff}
	icmp := func(op byte, a, b uint64) bool {
		switch op - 0x51 {
		case 0:
			return a == b
		case 1:
			return a != b
		case 2:
			return int64(a) < int64(b)
		case 3:
			return a < b
		case 4:
			return int64(a) > int64(b)
		case 5:
			return a > b
		case 6:
			return int64(a) <= int64(b)
		case 7:
			return a <= b
		case 8:
			return int64(a) >= int64(b)
		}
		return a >= b
	}
	for op := byte(0x51); op <= 0x5a; op++ {
		for _, a := range ints {
			for _, b := range ints {
				want := uint64(222)
				if icmp(op, a, b) {
					want = 111
				}
				for _, n := range []string{"i64.%x", "i64l.%x"} {
					fn, _ := inst.Func(fmt.Sprintf(n, op))
					got, err := task.Call(fn, a, b, 111, 222)
					if err != nil || got != want {
						t.Errorf(n+"(%#x, %#x) = %d, %v; want %d", op, a, b, got, err, want)
					}
				}
			}
		}
	}
	floats := []float64{0, -1, 1, math.Inf(1), math.NaN()}
	fcmp := func(op byte, a, b float64) bool {
		switch op - 0x61 {
		case 0:
			return a == b
		case 1:
			return a != b
		case 2:
			return a < b
		case 3:
			return a > b
		case 4:
			return a <= b
		}
		return a >= b
	}
	for op := byte(0x61); op <= 0x66; op++ {
		for _, a := range floats {
			for _, b := range floats {
				want := 2.5
				if fcmp(op, a, b) {
					want = 1.5
				}
				fn, _ := inst.Func(fmt.Sprintf("f64.%x", op))
				got, err := task.Call(fn, math.Float64bits(a), math.Float64bits(b), math.Float64bits(1.5), math.Float64bits(2.5))
				if err != nil || math.Float64frombits(got) != want {
					t.Errorf("f64.%x(%v, %v) = %v, %v; want %v", op, a, b, math.Float64frombits(got), err, want)
				}
				wanti := uint64(9)
				if fcmp(op, a, b) {
					wanti = 7
				}
				fn, _ = inst.Func(fmt.Sprintf("f64i.%x", op))
				got, err = task.Call(fn, math.Float64bits(a), math.Float64bits(b), 7, 9)
				if err != nil || got != wanti {
					t.Errorf("f64i.%x(%v, %v) = %v, %v; want %v", op, a, b, got, err, wanti)
				}
			}
		}
	}
}

func TestTailCalls(t *testing.T) {
	i64 := []ValType{I64}
	rcall := func(fn uint64) []byte { return cat([]byte{0x12}, leb(fn)) }
	// The table has function i at entry i, of type i (one import first).
	rcallInd := func(fn uint64) []byte { return cat(i32c(int32(fn)), []byte{0x13}, leb(fn), []byte{0}) }
	fourteen := make([]ValType, 14)
	for i := range fourteen {
		fourteen[i] = I64
	}
	five := []ValType{I64, I64, I64, I64, I64}
	// pinned sets locals 1 to 5 to x*mul+k and returns the code that adds
	// each of them twice to what is on the stack: each is touched three
	// times, and so has a register of its own.
	pinned := func(mul int64) (set, use []byte) {
		for k := range uint64(5) {
			set = cat(set, get(0), i64c(mul), []byte{0x7e}, i64c(int64(k+1)), []byte{0x7c}, tee(k+1), []byte{0x1a})
			use = cat(use, get(k+1), []byte{0x7c}, get(k+1), i64c(int64(k+1)), []byte{0x7e, 0x7c})
		}
		return
	}
	keepSet, keepUse := pinned(1)
	tailSet, tailUse := pinned(7)
	leafSet, leafUse := pinned(3)
	m := tmod{
		imports: []tfunc{{name: "twice", params: i64, results: i64}}, // 0
		funcs: []tfunc{
			// 1: the sum of 1 to n, one tail call for each, deeper than
			// the stack would be with calls.
			{name: "sum", params: []ValType{I64, I64}, results: i64, body: cat(
				get(0), []byte{0x50}, if_(void), get(1), []byte{0x0f}, end,
				get(0), i64c(1), []byte{0x7d}, get(1), get(0), []byte{0x7c}, rcall(1))},
			// 2 and 3: whether n is even, through the table.
			{name: "even", params: i64, results: i64, body: cat(
				get(0), []byte{0x50}, if_(void), i64c(1), []byte{0x0f}, end, get(0), i64c(1), []byte{0x7d}, rcallInd(3))},
			{name: "odd", params: i64, results: i64, body: cat(
				get(0), []byte{0x50}, if_(void), i64c(0), []byte{0x0f}, end, get(0), i64c(1), []byte{0x7d}, rcallInd(2))},
			// 4: an import as the callee.
			{name: "viahost", params: i64, results: i64, body: cat(get(0), i64c(1), []byte{0x7c}, rcall(0))},
			// 5 and 6: a callee with arguments on the stack: a call and a
			// return.
			{name: "many", params: fourteen, results: i64, body: func() []byte {
				b := get(0)
				for i := 1; i < 14; i++ {
					b = cat(b, i64c(3), []byte{0x7e}, get(uint64(i)), []byte{0x7c})
				}
				return b
			}()},
			{name: "tomany", params: i64, results: i64, body: func() []byte {
				var b []byte
				for i := range 14 {
					b = cat(b, get(0), i64c(int64(i)), []byte{0x7c})
				}
				return cat(b, rcall(5))
			}()},
			// 7, 8 and 9: the locals of keeper stay in their registers
			// over tailer, which has registers of its own and leaves
			// leaf to return.
			{name: "keeper", params: i64, results: i64, locals: five, body: cat(keepSet, get(0), call(8), keepUse)},
			{name: "tailer", params: i64, results: i64, locals: five, body: cat(tailSet, get(0), tailUse, rcallInd(9))},
			{name: "leaf", params: i64, results: i64, locals: five, body: cat(leafSet, get(0), leafUse)},
			// 10: a float argument.
			{name: "fsum", params: []ValType{F64, I64}, results: []ValType{F64}, body: cat(
				get(1), []byte{0x50}, if_(void), get(0), []byte{0x0f}, end,
				get(0), []byte{0x44}, binary64(1.5), []byte{0xa0}, get(1), i64c(1), []byte{0x7d}, rcall(10))},
			// 11: the tail call of an indirect call whose callee has
			// arguments on the stack.
			{name: "tomanyind", params: i64, results: i64, body: func() []byte {
				var b []byte
				for i := range 14 {
					b = cat(b, get(0), i64c(int64(i)), []byte{0x7c})
				}
				return cat(b, rcallInd(5))
			}()},
			// 12: fsum for Call, which passes integers.
			{name: "fsumw", params: []ValType{I64, I64}, results: i64, body: cat(get(1), []byte{0xbf}, get(0), call(10), []byte{0xbd})},
		},
	}
	inst := instance(t, m, map[string]HostFunc{"twice": func(_ *Task, a []uint64) bool { a[0] *= 2; return false }}, nil)
	uses := func(x, mul uint64) (v uint64) {
		for k := uint64(1); k <= 5; k++ {
			v += (x*mul + k) * (1 + k)
		}
		return v
	}
	leaf := func(y uint64) uint64 { return y + uses(y, 3) }
	tailer := func(x uint64) uint64 { return leaf(x + uses(x, 7)) }
	many := func(a uint64) uint64 {
		v := a
		for i := 1; i < 14; i++ {
			v = v*3 + a + uint64(i)
		}
		return v
	}
	const deep = 1 << 20 // 512 KiB of stack has no room for so many frames
	for _, c := range []struct {
		name string
		args []uint64
		want uint64
	}{
		{"sum", []uint64{deep, 0}, deep * (deep + 1) / 2},
		{"even", []uint64{deep + 1}, 0}, {"even", []uint64{deep}, 1}, {"odd", []uint64{7}, 1},
		{"viahost", []uint64{20}, 42},
		{"tomany", []uint64{2}, many(2)}, {"tomanyind", []uint64{5}, many(5)},
		{"keeper", []uint64{11}, tailer(11) + uses(11, 1)},
		{"fsumw", []uint64{1000, math.Float64bits(0.25)}, math.Float64bits(0.25 + 1500)},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := run(t, inst, c.name, c.args...); got != c.want {
				t.Errorf("%s%v = %#x, want %#x", c.name, c.args, got, c.want)
			}
		})
	}
}

// TestLeafRegisters checks a function that calls nothing and has more
// locals in registers than pinRegs has: some in leafRegs, and, where there
// are more still, in leafMore, which are argument registers. Parameters
// arrive in those, so none of them may be the home of another parameter
// that moves before it does: here the locals weigh more than the
// parameters, which come last, in leafMore if any may.
func TestLeafRegisters(t *testing.T) {
	const nparams, nlocals = 8, 16
	var body []byte
	for k := range nlocals {
		body = cat(body, get(uint64(k%nparams)), i64c(int64(k+3)), []byte{0x7e}, set(uint64(nparams+k))) // l = p*(k+3)
	}
	body = cat(body, i64c(0))
	for round := range 7 {
		for k := range nlocals {
			body = cat(body, get(uint64(nparams+k)), i64c(int64(round)), []byte{0x7c, 0x85}) // acc ^= l + round
		}
	}
	for i := range nparams {
		body = cat(body, get(uint64(i)), get(uint64(i)), []byte{0x7e, 0x7c}) // acc += p*p
	}
	params := make([]ValType, nparams)
	locals := make([]ValType, nlocals)
	for i := range params {
		params[i] = I64
	}
	for i := range locals {
		locals[i] = I64
	}
	inst := instance(t, tmod{funcs: []tfunc{{name: "leaf", params: params, results: []ValType{I64}, locals: locals, body: body}}}, nil, nil)
	want := func(p []uint64) uint64 {
		var l [nlocals]uint64
		for k := range l {
			l[k] = p[k%nparams] * uint64(k+3)
		}
		acc := uint64(0)
		for round := range 7 {
			for k := range l {
				acc ^= l[k] + uint64(round)
			}
		}
		for i := range nparams {
			acc += p[i] * p[i]
		}
		return acc
	}
	for trial := range 20 {
		p := make([]uint64, nparams)
		for i := range p {
			p[i] = uint64(trial*1000+i*7919+1) * 0x9e3779b97f4a7c15
		}
		if got, w := run(t, inst, "leaf", p...), want(p); got != w {
			t.Fatalf("leaf%v = %#x, want %#x", p, got, w)
		}
	}
}

// TestLocalsAcrossCalls checks a function that calls, in a loop, and has
// more locals that it uses often than pinRegs has: those after them are in
// leafRegs, which every call takes, so each call stores them to their slots
// and loads them back. The calls are a direct one, an indirect one and one
// of the host, which runs Go.
func TestLocalsAcrossCalls(t *testing.T) {
	const nlocals = 14
	i64 := []ValType{I64}
	// Function 0 is the import, 1 mix(a, b) = a*3 + b (also entry 1 of
	// the table, of type 1), and 2 the caller(n), whose locals 1 to 14 are
	// used eight times or more a round, against three calls.
	var body []byte
	for j := range nlocals {
		body = cat(body, get(0), i64c(int64(j+1)), []byte{0x7e}, set(uint64(1+j))) // l = n*(j+1)
	}
	body = cat(body, loop(0x40))
	for range 4 {
		for j := range nlocals {
			// l = l*31 + j + n
			body = cat(body, get(uint64(1+j)), i64c(31), []byte{0x7e}, i64c(int64(j)), []byte{0x7c}, get(0), []byte{0x7c}, set(uint64(1+j)))
		}
	}
	// l1 += mix(l2, l3); l4 += mix via the table(l5, l6); l7 += twice(l8)
	body = cat(body, get(1), get(2), get(3), call(1), []byte{0x7c}, set(1))
	body = cat(body, get(4), get(5), get(6), i32c(1), []byte{0x11}, leb(1), []byte{0}, []byte{0x7c}, set(4))
	body = cat(body, get(7), get(8), call(0), []byte{0x7c}, set(7))
	// n -= 1; again while n != 0
	body = cat(body, get(0), i64c(1), []byte{0x7d}, tee(0), []byte{0x50, 0x45}, brIf(0), end)
	body = cat(body, i64c(0))
	for j := range nlocals {
		body = cat(body, get(uint64(1+j)), i64c(int64(j)), []byte{0x89}, []byte{0x85}) // acc ^= rotl(l, j)
	}
	locals := make([]ValType, nlocals)
	for i := range locals {
		locals[i] = I64
	}
	m := tmod{
		imports: []tfunc{{name: "twice", params: i64, results: i64}},
		funcs: []tfunc{
			{name: "mix", params: []ValType{I64, I64}, results: i64, body: cat(get(0), i64c(3), []byte{0x7e}, get(1), []byte{0x7c})},
			{name: "caller", params: i64, results: i64, locals: locals, body: body},
		},
	}
	inst := instance(t, m, map[string]HostFunc{"twice": func(_ *Task, a []uint64) bool { a[0] *= 2; return false }}, nil)
	want := func(n uint64) uint64 {
		var l [nlocals + 1]uint64
		for j := range nlocals {
			l[1+j] = n * uint64(j+1)
		}
		for {
			for range 4 {
				for j := range nlocals {
					l[1+j] = l[1+j]*31 + uint64(j) + n
				}
			}
			l[1] += l[2]*3 + l[3]
			l[4] += l[5]*3 + l[6]
			l[7] += l[8] * 2
			if n--; n == 0 {
				break
			}
		}
		acc := uint64(0)
		for j := range nlocals {
			acc ^= bits.RotateLeft64(l[1+j], j)
		}
		return acc
	}
	for _, n := range []uint64{1, 2, 7, 100, 1000} {
		if got, w := run(t, inst, "caller", n), want(n); got != w {
			t.Fatalf("caller(%d) = %#x, want %#x", n, got, w)
		}
	}
	// The locals did go to leafRegs: the test is about them.
	mod, _ := Decode(m.bytes())
	c := newCompiler(mod, pageSize, false)
	c.function(2)
	if len(c.across) == 0 && len(leafRegs) > 0 {
		t.Errorf("no local of the caller is in a register that calls take")
	}
}
