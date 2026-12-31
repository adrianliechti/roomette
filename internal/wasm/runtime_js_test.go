//go:build js

package wasm

import (
	"encoding/binary"
	"math/rand"
	"syscall/js"
	"testing"
)

// TestRuntimeClears checks that a table of the runtime is empty after it is
// cleared, whether its log had room for the places that were filled or not:
// the table of pages, the jump cache and the pages that code ran from. They
// are cleared by a flush of everything and by a switch to another address
// space.
func TestRuntimeClears(t *testing.T) {
	const cpu, regs, pgd, vas = 0x1000, 0x2000, 0x10000, 4096
	webAssembly := js.Global().Get("WebAssembly")
	ram := make([]byte, 1<<20)
	// Every page from 0x400000 on is the page at 0xf0000.
	pte := func(table, i, to, flags uint64) {
		binary.LittleEndian.PutUint64(ram[table+i*8:], to>>12<<10|flags|pteV)
	}
	pte(pgd, 0, pgd+0x1000, 0)
	pte(pgd+0x1000, 0, pgd+0x2000, 0)
	for l := range uint64(vas / 512) {
		pte(pgd+0x2000, 2+l, pgd+0x3000+l*0x1000, 0)
		for i := range uint64(512) {
			pte(pgd+0x3000+l*0x1000, i, 0xf0000, pteU|pteA|pteD|pteR|pteW)
		}
	}
	binary.LittleEndian.PutUint64(ram[cpu+cpuPGD:], pgd)
	memory := webAssembly.Get("Memory").New(map[string]any{"initial": len(ram) >> 16})
	js.CopyBytesToJS(js.Global().Get("Uint8Array").New(memory.Get("buffer")), ram)
	jit := webAssembly.Get("Memory").New(map[string]any{"initial": Pages})
	table := webAssembly.Get("Table").New(map[string]any{"initial": 1, "element": "anyfunc"})
	module := webAssembly.Get("Module").New(bytesToJS(Runtime(256, -1, 4, nil)))
	rt := webAssembly.Get("Instance").New(module, map[string]any{
		"env": map[string]any{"memory": memory, "jit": jit, "table": table}}).Get("exports")
	rt.Call("reset")
	bytes := js.Global().Get("Uint8Array").New(jit.Get("buffer"))
	state := make([]byte, wjBytes)
	// filled counts the places of each table that have a key.
	filled := func() (n [3]int) {
		js.CopyBytesToGo(state, bytes)
		for i, l := range []logged{tlbTable, jcTable, xTable} {
			stride := []int32{32, 16, 16}[i]
			for at := l.at; at < l.at+l.size; at += stride {
				for _, k := range l.keys {
					if binary.LittleEndian.Uint64(state[uint32(at)+k:]) != ^uint64(0) {
						n[i]++
						break
					}
				}
			}
		}
		return n
	}
	bigint := js.Global().Get("BigInt")
	run := func(space int) {
		// The budget is zero: run does nothing but look at the address space.
		js.Global().Get("DataView").New(memory.Get("buffer")).Call("setBigUint64", cpu+cpuPGD, bigint.Invoke(space), true)
		rt.Call("run", cpu, regs)
	}
	run(pgd)
	r := rand.New(rand.NewSource(1))
	for round, n := range []int{0, 1, 40, wjXLogN, wjXLogN + 1, 1000, wjTLBLogN, wjTLBLogN + 1, 3000, 2, 0, 700} {
		first := r.Intn(vas - n + 1)
		for i := range n {
			va := 0x400000 + (first+i)*4096
			if rt.Call("fill", bigint.Invoke(va+8), 8, []int{Load, Store}[r.Intn(2)]).Int() != 1 {
				t.Fatalf("no page at %#x", va)
			}
			rt.Call("jcput", va+r.Intn(1024)*4, 0, 0)
			rt.Call("xput", va, 0, 0xf0)
			if r.Intn(20) == 0 {
				// A page forgotten, and filled again.
				rt.Call("flush", va, 0, va+4096, 0)
				rt.Call("fill", bigint.Invoke(va), 8, Load)
				rt.Call("xput", va, 0, 0xf0)
			}
		}
		if got := filled(); got[0] != n || got[2] != min(n, wjXN) || n > 40 && got[1] < n/2 {
			t.Fatalf("round %d: %v places filled, of %d pages", round, got, n)
		}
		switch round % 3 {
		case 0:
			rt.Call("flush", 0, 0, 0, 0)
		case 1:
			run(pgd + 0x1000*(1+round))
			if got := filled(); got != [3]int{} {
				t.Fatalf("round %d: %v places filled in another address space", round, got)
			}
			run(pgd)
		case 2:
			for _, name := range []string{"tlbclear", "jcclear", "xclear"} {
				rt.Call(name)
			}
		}
		if got := filled(); got != [3]int{} {
			t.Fatalf("round %d: %v places filled after a clear, of %d pages", round, got, n)
		}
	}
}
