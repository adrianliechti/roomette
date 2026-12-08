//go:build arm64 || amd64

package kernel

import (
	"bytes"
	"testing"
)

// bulk runs memory.copy and memory.fill for every length that a step of
// the routines begins or ends at, from targets and sources that are and are
// not aligned, for copies whose target begins inside the source or just
// before it, and for the pages of a range from the last to the first; and
// compares the whole memory with what Go's copy makes.
func bulk(t *testing.T) {
	inst := instance(t, tmod{funcs: []tfunc{
		{name: "copy", params: []ValType{I32, I32, I32}, body: cat(get(0), get(1), get(2), []byte{0xfc, 10, 0, 0})},
		{name: "fill", params: []ValType{I32, I32, I32}, body: cat(get(0), get(1), get(2), []byte{0xfc, 11, 0})},
	}}, nil, nil)
	data := inst.mem
	want := make([]byte, len(data))
	task := inst.NewTask()
	call := func(name string, args ...uint64) {
		t.Helper()
		fn, _ := inst.Func(name)
		if _, err := task.Call(fn, args...); err != nil {
			t.Fatalf("%s%v: %v", name, args, err)
		}
	}
	pattern := func() {
		for i := range data {
			data[i] = byte(i*131 + i>>8)
		}
		copy(want, data)
	}
	var lengths []int
	for n := range 340 {
		lengths = append(lengths, n)
	}
	lengths = append(lengths, 511, 512, 513, 1000, 4095, 4096, 4097, 8191, 8192)

	pattern()
	for _, n := range lengths {
		for _, at := range []int{0, 1, 7, 8, 13, 63} {
			to := 0x4000 + at
			// Apart, with the target above and below the source.
			for _, from := range []int{0x1000 + 3*at, 0x9000 - at} {
				copy(want[to:], want[from:from+n])
				call("copy", uint64(to), uint64(from), uint64(n))
			}
			// The target inside the source, and the source inside the target.
			for _, d := range []int{0, 1, 2, 7, 8, 15, 16, 17, 31, 32, 33, 63, 64, 65, 100} {
				copy(want[to+d:], want[to:to+n])
				call("copy", uint64(to+d), uint64(to), uint64(n))
				copy(want[to:], want[to+d:to+d+n])
				call("copy", uint64(to), uint64(to+d), uint64(n))
			}
		}
		if !bytes.Equal(data, want) {
			t.Fatalf("copies of %d bytes are wrong", n)
		}
	}

	// Sources that each end where the last one began, or just below: to
	// targets apart, to targets that begin inside the source and to
	// targets that the source begins inside.
	for _, n := range []int{2047, 2048, 4080, 4096} {
		for _, d := range []int{0x8000, 4095, 64, 1, -1, -64, -4095} {
			pattern()
			for from := 0x6000; from >= 0x2000; from -= 0x1000 {
				copy(want[from+d:], want[from:from+n])
				call("copy", uint64(from+d), uint64(from), uint64(n))
			}
			if !bytes.Equal(data, want) {
				t.Fatalf("copies of %d bytes to %d bytes further, from the last page to the first, are wrong", n, d)
			}
		}
	}

	pattern()
	for _, n := range lengths {
		for _, at := range []int{0, 1, 31, 32, 33, 63, 64} {
			for i, v := range []byte{0, 0xab, 0} {
				to := 0x2000 + 0x3000*i + at
				// A value of more than a byte: only its low byte counts.
				for j := range want[to : to+n] {
					want[to+j] = v
				}
				call("fill", uint64(to), 0x100|uint64(v), uint64(n))
			}
		}
		if !bytes.Equal(data, want) {
			t.Fatalf("fills of %d bytes are wrong", n)
		}
		// The zeros of this length are gone for the next one.
		pattern()
	}
}

func TestBulk(t *testing.T) { bulk(t) }
