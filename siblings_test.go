//go:build arm64 || amd64

package roomette

import "testing"

// The same 64-byte chunk mask tracks code coverage and changed bytes.
func TestCodeChunkMasks(t *testing.T) {
	for _, c := range []struct {
		from, to int
		want     uint64
	}{
		{0, 0, 0},
		{0, 1, 1},
		{0, 64, 1},
		{0, 65, 3},
		{63, 65, 3},
		{64, 70, 2},
		{100, 300, 0b11110},
		{4090, 4096, 1 << 63},
		{0, 4096, ^uint64(0)},
	} {
		if got := chunkMask(c.from, c.to); got != c.want {
			t.Errorf("chunkMask(%d, %d) = %#x, want %#x", c.from, c.to, got, c.want)
		}
	}
	a, b := make([]byte, 1<<12), make([]byte, 1<<12)
	if got := changedChunks(a, b); got != 0 {
		t.Errorf("two pages that are the same differ in %#x", got)
	}
	b[0], b[63], b[64], b[4095] = 1, 1, 1, 1
	if got, want := changedChunks(a, b), uint64(3|1<<63); got != want {
		t.Errorf("changedChunks = %#x, want %#x", got, want)
	}
}
