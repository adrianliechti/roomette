//go:build !race

package mmu

import (
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/mmu/mmutest"
)

// A store of one, two, four or eight bytes reaches memory once: the store
// that another CPU makes when it has seen it stays.
func TestCopyStoresOnce(t *testing.T) {
	d := mmutest.Time(t)
	for _, n := range []int{1, 2, 4, 8} {
		words := make([]uint64, 16) // aligned, and the place in a cache line of its own
		at := unsafe.Slice((*byte)(unsafe.Pointer(&words[8])), n)
		var token, done atomic.Uint64
		var stop atomic.Bool
		over := make(chan struct{})
		go func() {
			defer close(over)
			zero, seen := make([]byte, 8), uint64(0)
			for !stop.Load() {
				if now := token.Load(); now != seen {
					seen = now
					Copy(at, zero[:n])
					done.Store(now)
				}
			}
		}()
		lost, rounds := mmutest.Releases(t, unsafe.Pointer(&words[8]), n, &token, &done, d)
		stop.Store(true)
		<-over
		if lost != 0 {
			t.Errorf("%d bytes: %d of %d stores reached memory twice", n, lost, rounds)
		}
	}
}

// A store of two, four or eight bytes reaches memory whole: another CPU
// sees all of it or none.
func TestCopyStoresWhole(t *testing.T) {
	d := mmutest.Time(t)
	for _, n := range []int{2, 4, 8} {
		words := make([]uint64, 16)
		at := unsafe.Slice((*byte)(unsafe.Pointer(&words[8])), n)
		var stop atomic.Bool
		over := make(chan struct{})
		go func() {
			defer close(over)
			values := [2][]byte{make([]byte, 8), {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}
			for i := 0; !stop.Load(); i++ {
				Copy(at, values[i&1][:n])
			}
		}()
		all := ^uint64(0) >> (64 - 8*n)
		for end := time.Now().Add(d); time.Now().Before(end); {
			for range 1000 {
				if v := atomic.LoadUint64(&words[8]); v != 0 && v != all {
					stop.Store(true)
					<-over
					t.Fatalf("%d bytes: half a store in memory: %#x", n, v)
				}
			}
		}
		stop.Store(true)
		<-over
	}
}
