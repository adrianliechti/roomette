//go:build linux && (arm64 || amd64)

package kernel

import (
	"errors"
	"testing"

	"github.com/adrianliechti/roomette/internal/host"
)

// TestMemoryFault has compiled code read and write beyond its memory, into
// the address space that the memory reserves: each access is an error of
// the call, which names the function and the address, and the instance and
// the program go on.
func TestMemoryFault(t *testing.T) {
	i32, i64 := []ValType{I32}, []ValType{I64}
	m := tmod{funcs: []tfunc{
		{name: "peek", params: i32, results: i64, body: cat(get(0), mem(0x29, 0))},
		{name: "poke", params: []ValType{I32, I64}, body: cat(get(0), get(1), mem(0x37, 0))},
		// A fault in a function that another one called.
		{name: "deep", params: i32, results: i64, body: cat(get(0), call(0))},
	}}
	// A name section that names the first two functions.
	names := vec(cat(leb(0), name("peek_function")), cat(leb(1), name("poke_function")))
	b := cat(m.bytes(), section(0, cat(name("name"), []byte{1}, leb(uint64(len(names))), names)))
	mod, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := host.Reserve(mod.Reserve(pageSize))
	if err != nil {
		t.Fatal(err)
	}
	defer host.Release(reserved)
	if err := host.Commit(reserved[:pageSize]); err != nil {
		t.Fatal(err)
	}
	// The code is taken from a cache, so its fault stub is where the
	// cache's data has it.
	inst := cachedInstance(t, mod, Options{Memory: reserved[:pageSize]})
	defer inst.Close()
	if inst.unwatch == nil {
		t.Fatal("the code's faults are not watched")
	}

	call := func(fn string, args ...uint64) (uint64, error) {
		i, _ := inst.Func(fn)
		return inst.NewTask().Call(i, args...)
	}
	fault := func(fn string, addr uint64, in string, args ...uint64) {
		t.Helper()
		_, err := call(fn, args...)
		var trap *Trap
		if !errors.As(err, &trap) || trap.Code != trapFault || trap.Addr != addr || trap.Host || trap.Func != in {
			t.Fatalf("%s%v: %v (%+v)", fn, args, err, trap)
		}
	}
	for range 3 {
		fault("peek", 2*pageSize, "peek_function", 2*pageSize)
		fault("poke", 5*pageSize+8, "poke_function", 5*pageSize+8, 1)
		fault("deep", 1<<31, "peek_function", 1<<31)
		reserved[8] = 42
		if v, err := call("peek", 8); err != nil || v != 42 {
			t.Fatalf("peek after a fault: %d, %v", v, err)
		}
	}
	if _, err := call("deep", 1<<20); err.Error() != "kernel: memory fault at memory address 0x100000 in peek_function" {
		t.Fatalf("error: %v", err)
	}

	// A fault of Go's own is Go's still.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("no panic from a nil pointer")
			}
		}()
		var p *int
		t.Log(*p)
	}()
}
