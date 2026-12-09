// Package mmutest has what the tests of the guest's memory and of its CPUs
// share: a second CPU, which the test itself is, at a place in memory that
// the code under test stores into.
package mmutest

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// Time is how long a test of two CPUs at one place runs: it skips the test
// on a host with one processor, where nothing happens between two stores
// of the other.
func Time(t *testing.T) time.Duration {
	if min(runtime.NumCPU(), runtime.GOMAXPROCS(0)) < 2 {
		t.Skip("requires two runnable processors")
	}
	if testing.Short() {
		return 50 * time.Millisecond
	}
	return 300 * time.Millisecond
}

// Releases hands a lock to and fro, for a time, between its caller and
// another CPU, which releases it with the store under test: of zero, to
// the n bytes at word, which is aligned to eight bytes. Each time, the
// caller takes the lock (the lowest bit at word), tells the other with one
// more at token, takes the lock again as soon as the other's store has
// released it, and looks whether it still holds it once the other, done
// with the store, has written what it read of token to done. Releases
// returns how often it did not hold it then, and of how many times: a
// store that reaches memory twice releases the lock the second time for
// its caller.
func Releases(t *testing.T, word unsafe.Pointer, n int, token, done *atomic.Uint64, d time.Duration) (lost, rounds int) {
	t.Helper()
	take := func() bool { return atomic.CompareAndSwapUint32((*uint32)(word), 0, 1) }
	held := func() bool { return atomic.LoadUint32((*uint32)(word)) == 1 }
	drop := func() { atomic.StoreUint32((*uint32)(word), 0) }
	if n == 8 {
		take = func() bool { return atomic.CompareAndSwapUint64((*uint64)(word), 0, 1) }
		held = func() bool { return atomic.LoadUint64((*uint64)(word)) == 1 }
		drop = func() { atomic.StoreUint64((*uint64)(word), 0) }
	}
	end := time.Now().Add(d)
	deadline := end.Add(time.Second)
	wait := func(ready func() bool) bool {
		for spins := 0; !ready(); spins++ {
			if spins%256 == 255 {
				if time.Now().After(deadline) {
					t.Errorf("store handshake stalled after %d rounds", rounds)
					return false
				}
				runtime.Gosched()
			}
		}
		return true
	}
	for time.Now().Before(end) {
		if !wait(take) {
			break
		}
		next := token.Add(1)
		if !wait(take) || !wait(func() bool { return done.Load() == next }) {
			break
		}
		rounds++
		if !held() {
			lost++
		}
		drop()
	}
	return lost, rounds
}

// Word is the eight bytes of guest memory at p, which is aligned, for the
// test's atomic accesses.
func Word(p *byte) *atomic.Uint64 { return (*atomic.Uint64)(unsafe.Pointer(p)) }
