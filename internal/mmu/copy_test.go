package mmu

import (
	"bytes"
	"testing"
)

// Copy copies what copy does, of every length and at every alignment, and
// nothing beside it.
func TestCopy(t *testing.T) {
	src := make([]byte, 160)
	for i := range src {
		src[i] = byte(i*7 + 1)
	}
	for n := 0; n <= 80; n++ {
		for from := range 8 {
			for to := range 8 {
				got, want := bytes.Repeat([]byte{0xa5}, 160), bytes.Repeat([]byte{0xa5}, 160)
				copy(want[16+to:][:n], src[from:])
				if done := Copy(got[16+to:][:n], src[from:]); done != n || !bytes.Equal(got, want) {
					t.Fatalf("%d bytes from %d to %d: %d copied\n got %x\nwant %x", n, from, to, done, got, want)
				}
				// As copy, it takes the shorter of the two.
				got = bytes.Repeat([]byte{0xa5}, 160)
				if done := Copy(got[16+to:], src[from:][:n]); done != n || !bytes.Equal(got, want) {
					t.Fatalf("%d bytes from %d to a longer place at %d: %d copied\n got %x\nwant %x", n, from, to, done, got, want)
				}
			}
		}
		// And a place that begins below the one it is copied from, as a
		// repeated MOVS of the guest's may have it.
		for back := 1; back <= 20; back++ {
			got, want := bytes.Clone(src), bytes.Clone(src)
			copy(want[32-back:][:n], want[32:])
			if Copy(got[32-back:][:n], got[32:]); !bytes.Equal(got, want) {
				t.Fatalf("%d bytes to %d below:\n got %x\nwant %x", n, back, got, want)
			}
		}
	}
}

// A partial vector may end exactly at the end of either allocation.
func TestCopyAtAllocationEnd(t *testing.T) {
	src := bytes.Repeat([]byte{0x5a}, 4096)
	dst := bytes.Repeat([]byte{0}, len(src))
	for n := 1; n <= 64; n++ {
		start := len(src) - n
		if Copy(dst[start:], src[start:]) != n || !bytes.Equal(dst[start:], src[start:]) {
			t.Fatalf("copy of the final %d bytes", n)
		}
	}
}

// What Copy costs beside copy, for the accesses that an interpreter makes
// most.
func BenchmarkCopy(b *testing.B) {
	src, dst := make([]byte, 128), make([]byte, 128)
	for _, n := range []int{1, 2, 4, 8, 16, 32, 64} {
		b.Run("Copy/"+string(rune('0'+n/10))+string(rune('0'+n%10)), func(b *testing.B) {
			for i := 0; b.Loop(); i++ {
				Copy(dst[i&7:][:n], src[i&15:])
			}
		})
		b.Run("copy/"+string(rune('0'+n/10))+string(rune('0'+n%10)), func(b *testing.B) {
			for i := 0; b.Loop(); i++ {
				copy(dst[i&7:][:n], src[i&15:])
			}
		})
	}
}
