//go:build !race

package x64

import (
	"sync/atomic"
	"testing"
	"unsafe"
)

// Another CPU of the guest stores into code that this one's interpreter
// runs: the interpreter remembers what an instruction's bytes decode to,
// and a store between its look at the bytes and its remembering them must
// not leave it with an instruction that the bytes are not.
func TestFetchWhileAnotherCPUStores(t *testing.T) {
	c, m, r := testCPU(t)
	// The constant aligned to four bytes: an ARM64 processor without
	// FEAT_LSE2 takes an alignment fault for an atomic store that is not.
	copy(m.page[0][3:], []byte{0xb8, 0, 0, 0, 0, 0xf4}) // mov eax, imm32; hlt
	imm := (*uint32)(unsafe.Pointer(&m.page[0][4]))
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Two stores close to each other, the second while the first
		// is being found, and then none for a while.
		seed := uint32(1)
		for v := uint32(1); !stop.Load(); v += 2 {
			atomic.StoreUint32(imm, v)
			seed = seed*1664525 + 1013904223
			for k := seed >> 22; k > 0; k-- {
				_ = stop.Load()
			}
			atomic.StoreUint32(imm, v+1)
			for range 20000 {
				_ = stop.Load()
			}
		}
	}()
	for range 400000 {
		before := atomic.LoadUint32(imm)
		r.rip = 3
		ev := run(c, 16)
		if after := atomic.LoadUint32(imm); ev != gpf || before == after && r.gpr[0] != uint64(after) {
			stop.Store(true)
			<-done
			t.Fatalf("event %d: the instruction loaded %d, and the page had %d before and %d after", ev, r.gpr[0], before, after)
		}
	}
	stop.Store(true)
	<-done
}
