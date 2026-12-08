//go:build arm64 || amd64

package kernel

import "testing"

// A bulkMode is a way to copy and to fill that the benchmarks time: set
// chooses it for the instances made from then on and returns what undoes
// that.
type bulkMode struct {
	name string
	set  func() func()
}

// BenchmarkBulk times memory.copy and memory.fill for a page of 4 KiB,
// which is most of what the kernel moves and clears: between two pages
// that stay in the cache, and between a buffer of 1 MiB that does and
// pages that do not, as a program reads and writes a file. Those pages
// come one after the other, from the first to the last (up) or from the
// last to the first (down): the processor fetches ahead of a copy that
// goes the same way, across the pages.
func BenchmarkBulk(b *testing.B) {
	const (
		page   = 4096
		buffer = 1 << 20   // what a program reads into and writes from
		far    = 128 << 20 // more than the caches hold
		large  = 1 << 20   // where the pages that are not in the cache begin
		small  = large + far + buffer
		down   = 1<<32 - page
	)
	// Each function runs count times, on the page at to and at from plus
	// what the mask leaves of a position that a step moves each time.
	at := func(base, position, mask uint64) []byte {
		return cat(get(base), get(position), get(mask), []byte{0x71, 0x6a})
	}
	step := func(position, by uint64) []byte {
		return cat(get(position), get(by), []byte{0x6a}, set(position))
	}
	next := cat(step(7, 5), step(8, 6), get(2), i32c(1), []byte{0x6b}, tee(2), brIf(0), end)
	params := []ValType{I32, I32, I32, I32, I32, I32, I32}
	m := tmod{funcs: []tfunc{
		{name: "copy", params: params, locals: []ValType{I32, I32},
			body: cat(loop(void), at(0, 7, 3), at(1, 8, 4), i32c(page), []byte{0xfc, 10, 0, 0}, next)},
		{name: "fill", params: params, locals: []ValType{I32, I32},
			body: cat(loop(void), at(0, 7, 3), get(1), i32c(page), []byte{0xfc, 11, 0}, next)},
	}}
	mod, err := Decode(m.bytes())
	if err != nil {
		b.Fatal(err)
	}
	memory := make([]byte, small+2*buffer)
	for i := range memory {
		memory[i] = byte(i)
	}
	// The arguments: to, from or the byte, the count, the masks of to and
	// of from, and their steps.
	time := func(b *testing.B, mode bulkMode, name string, args ...uint64) {
		defer mode.set()()
		inst, err := Instantiate(mod, Options{Memory: memory})
		if err != nil {
			b.Fatal(err)
		}
		defer inst.Close()
		fn, _ := inst.Func(name)
		task := inst.NewTask()
		args[2] = uint64(b.N)
		b.SetBytes(page)
		b.ResetTimer()
		if _, err := task.Call(fn, args...); err != nil {
			b.Fatal(err)
		}
	}
	for _, mode := range bulkModes {
		name := func(name string) string {
			if mode.name == "" {
				return name
			}
			return name + "/" + mode.name
		}
		if mode.name != "stores" {
			b.Run(name("copy/cached"), func(b *testing.B) { time(b, mode, "copy", small, large, 0, 0, 0, 0, 0) })
			b.Run(name("copy/from-far/up"), func(b *testing.B) { time(b, mode, "copy", small, large, 0, buffer-1, far-1, page, page) })
			b.Run(name("copy/from-far/down"), func(b *testing.B) { time(b, mode, "copy", small, large, 0, buffer-1, far-1, page, down) })
			b.Run(name("copy/to-far/up"), func(b *testing.B) { time(b, mode, "copy", large, small, 0, far-1, buffer-1, page, page) })
			b.Run(name("copy/to-far/down"), func(b *testing.B) { time(b, mode, "copy", large, small, 0, far-1, buffer-1, down, page) })
		}
		if mode.name == "" || mode.name == "stores" {
			b.Run(name("fill/cached"), func(b *testing.B) { time(b, mode, "fill", small, 0, 0, 0, 0, 0, 0) })
			b.Run(name("fill/far"), func(b *testing.B) { time(b, mode, "fill", large, 0, 0, far-1, 0, page, 0) })
		}
	}
}
