//go:build arm64

package kernel

import (
	"encoding/binary"
	"testing"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
)

// TestNative checks the native code of an import (Instance.SetNative): it
// answers for the import, with the caller's locals in registers that it
// changes kept, or has the host answer, with the arguments as they were.
func TestNative(t *testing.T) {
	i64 := []ValType{I64}
	// Function 0 is the import add(a, b), 1 caller(a, b, n), which adds
	// add(a, b) n times, with locals in registers that calls take, and
	// with what it adds to them changing each time.
	const nlocals = 12
	locals := make([]ValType, nlocals)
	for i := range locals {
		locals[i] = I64
	}
	var body []byte
	for j := range nlocals {
		body = cat(body, get(0), i64c(int64(j+1)), []byte{0x7e}, set(uint64(3+j)))
	}
	body = cat(body, loop(0x40))
	for range 3 {
		for j := range nlocals {
			body = cat(body, get(uint64(3+j)), i64c(7), []byte{0x7e}, get(1), []byte{0x7c}, set(uint64(3+j)))
		}
	}
	body = cat(body, get(3), get(0), get(1), call(0), []byte{0x7c}, set(3))
	body = cat(body, get(2), i64c(1), []byte{0x7d}, tee(2), []byte{0x50, 0x45}, brIf(0), end)
	body = cat(body, i64c(0))
	for j := range nlocals {
		body = cat(body, get(uint64(3+j)), []byte{0x85})
	}
	m := tmod{
		imports: []tfunc{{name: "add", params: []ValType{I64, I64}, results: i64}},
		funcs:   []tfunc{{name: "caller", params: []ValType{I64, I64, I64}, results: i64, locals: locals, body: body}},
	}
	asked := 0
	inst := instance(t, m, map[string]HostFunc{"add": func(_ *Task, a []uint64) bool {
		asked++
		a[0] = a[0]*1000 + a[1]
		return false
	}}, nil)
	want := func(a, b, n uint64, native bool) uint64 {
		var l [nlocals]uint64
		for j := range l {
			l[j] = a * uint64(j+1)
		}
		for ; n > 0; n-- {
			for range 3 {
				for j := range l {
					l[j] = l[j]*7 + b
				}
			}
			if native && a != 0 {
				l[0] += a + b
			} else {
				l[0] += a*1000 + b
			}
		}
		acc := uint64(0)
		for _, v := range l {
			acc ^= v
		}
		return acc
	}

	// The code: with a first argument of zero it has the host answer,
	// having changed the arguments; else it counts its calls in the word
	// its data points at and returns a + b, having changed every register
	// it may.
	var w []uint32
	w = append(w, 0xb4000000|uint32(17*4/4)<<5) // cbz x0, the host (patched below)
	skip := len(w) - 1
	w = append(w,
		0xf9400109, // ldr x9, [x8]
		0x91000529, // add x9, x9, #1
		0xf9000109, // str x9, [x8]
		0x8b010000, // add x0, x0, x1
	)
	for r := uint32(2); r <= 17; r++ {
		w = append(w, 0x92800000|r) // movn xr, #0
	}
	for v := uint32(0); v < 32; v++ {
		w = append(w, 0x6f07e400|v) // movi vv.2d, #-1
	}
	w = append(w, 0xd2800001, 0xd65f03c0) // mov x1, #0; ret
	w[skip] = 0xb4000000 | uint32(len(w)-skip)<<5
	w = append(w, 0xd2800000|0x1234<<5, 0xd2800021, 0xd65f03c0) // mov x0, #0x1234; mov x1, #1; ret
	code, err := host.MapCode(1 << 16)
	if err != nil {
		t.Fatal(err)
	}
	host.BeginWrite()
	for i, x := range w {
		binary.LittleEndian.PutUint32(code[4*i:], x)
	}
	host.EndWrite(unsafe.Pointer(&code[0]), 4*len(w))
	var calls uint64

	if got, w := run(t, inst, "caller", 3, 5, 10), want(3, 5, 10, false); got != w {
		t.Fatalf("without native code: %#x, want %#x", got, w)
	}
	if asked != 10 {
		t.Fatalf("the host was asked %d times, want 10", asked)
	}
	if !inst.SetNative("host", "add", uintptr(unsafe.Pointer(&code[0])), uintptr(unsafe.Pointer(&calls))) {
		t.Fatal("no native code for add")
	}
	asked = 0
	if got, w := run(t, inst, "caller", 3, 5, 10), want(3, 5, 10, true); got != w {
		t.Fatalf("with native code: %#x, want %#x", got, w)
	}
	if asked != 0 || calls != 10 {
		t.Fatalf("the host was asked %d times and the code %d, want 0 and 10", asked, calls)
	}
	if got, w := run(t, inst, "caller", 0, 5, 10), want(0, 5, 10, true); got != w {
		t.Fatalf("native code that has the host answer: %#x, want %#x", got, w)
	}
	if asked != 10 || calls != 10 {
		t.Fatalf("the host was asked %d times and the code %d, want 10 and 10", asked, calls)
	}
	inst.SetNative("host", "add", 0, 0)
	asked = 0
	if got, w := run(t, inst, "caller", 3, 5, 10), want(3, 5, 10, false); got != w || asked != 10 {
		t.Fatalf("without native code again: %#x, want %#x, and the host asked %d times", got, w, asked)
	}
}
