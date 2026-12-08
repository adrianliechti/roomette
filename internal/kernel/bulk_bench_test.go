//go:build arm64 || amd64

package kernel

import (
	"fmt"
	"testing"
)

// A bulkMode is a way to copy and to fill that the benchmarks time: set
// chooses it for the instances made from then on and returns what undoes
// that.
type bulkMode struct {
	name string
	set  func() func()
}

// BenchmarkBulk times memory.copy and memory.fill for a page of 4 KiB,
// which is most of what the kernel moves and clears: between two pages
// that stay in the cache, and from pages that are not in it into a buffer
// of 1 MiB that is, as a program reads a file. The target is a multiple of
// 4 KiB and some bytes above the source, since what a copy last stored and
// next loads are then the same bytes of two pages, which a processor may
// take for the same.
func BenchmarkBulk(b *testing.B) {
	const (
		page   = 4096
		buffer = 1 << 20   // what a program reads into
		far    = 128 << 20 // more than the caches hold
		source = 1 << 20
		target = source + far + buffer
	)
	// Each function runs count times, on the page at from or to plus what
	// the count of bytes so far leaves of the mask.
	at := func(base, mask uint64) []byte {
		return cat(get(base), get(5), get(mask), []byte{0x71, 0x6a}) // base + (done & mask)
	}
	next := cat(get(5), i32c(page), []byte{0x6a}, set(5), get(2), i32c(1), []byte{0x6b}, tee(2), brIf(0), end)
	params := []ValType{I32, I32, I32, I32, I32}
	m := tmod{funcs: []tfunc{
		{name: "copy", params: params, locals: []ValType{I32},
			body: cat(loop(void), at(0, 3), at(1, 4), i32c(page), []byte{0xfc, 10, 0, 0}, next)},
		{name: "fill", params: params, locals: []ValType{I32},
			body: cat(loop(void), at(0, 3), get(1), i32c(page), []byte{0xfc, 11, 0}, next)},
	}}
	mod, err := Decode(m.bytes())
	if err != nil {
		b.Fatal(err)
	}
	memory := make([]byte, target+2*buffer)
	for i := range memory {
		memory[i] = byte(i)
	}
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
		name := func(format string, args ...any) string {
			if mode.name == "" {
				return fmt.Sprintf(format, args...)
			}
			return fmt.Sprintf(format, args...) + "/" + mode.name
		}
		if mode.name != "stores" {
			for _, off := range []uint64{0, 16, 32, 64, 2048} {
				b.Run(name("copy/cached/+%d", off), func(b *testing.B) {
					time(b, mode, "copy", target+off, source, 0, 0, 0)
				})
				b.Run(name("copy/far/+%d", off), func(b *testing.B) {
					time(b, mode, "copy", target+off, source, 0, buffer-1, far-1)
				})
			}
		}
		if mode.name == "" || mode.name == "stores" {
			b.Run(name("fill/cached"), func(b *testing.B) { time(b, mode, "fill", target, 0, 0, 0, 0) })
			b.Run(name("fill/far"), func(b *testing.B) { time(b, mode, "fill", source, 0, 0, far-1, 0) })
		}
	}
}
