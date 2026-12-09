//go:build (arm64 || amd64) && !race

package a64

import (
	"fmt"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/mmu/mmutest"
)

// A store that releases a lock releases it once, whether the interpreter
// makes it or translated code: another CPU of the guest that takes the
// lock when it sees the store keeps it (mmutest.Releases, with the test as
// that CPU). The interpreter's store was Go's copy once, which stores two,
// four or eight bytes twice on an ARM64 host, and a byte on an x86-64 one.
func TestStoreReleasesOnce(t *testing.T) {
	d := mmutest.Time(t)
	stores := map[int]uint32{
		1: 0x3900003f, // strb wzr, [x1]
		2: 0x7900003f, // strh wzr, [x1]
		4: 0xb900003f, // str wzr, [x1]
		8: 0xf900003f, // str xzr, [x1]
	}
	for _, translated := range []bool{false, true} {
		for _, n := range []int{1, 2, 4, 8} {
			t.Run(fmt.Sprintf("%d bytes, translated %v", n, translated), func(t *testing.T) {
				m := newMachine(t)
				m.e.SetPGD(testPGD)
				ref := NewInterpreter(m.ram, m.e)
				ref.Share()
				// The lock at x1, the count that asks for a release 64
				// bytes on, and what the release answers 128 bytes on.
				m.code(codeVA,
					0xf940202a, // top: ldr x10, [x1, #0x40]
					0xeb09015f, // cmp x10, x9
					0x54ffffc0, // b.eq top
					0xaa0a03e9, // mov x9, x10
					stores[n],
					0xf900402a, // str x10, [x1, #0x80]
					0x17fffffa, // b top
				)
				m.setReg(1, dataVA)
				m.setReg(9, 0)
				le.PutUint64(m.ram[testRegs+RegPC:], codeVA)
				data := m.ram[m.phys(dataVA):]
				var stop atomic.Bool
				over := make(chan int)
				go func() {
					for fresh := true; !stop.Load(); fresh = false {
						le.PutUint64(m.ram[testCPU+CPUBudget:], 1<<12)
						steps, event := uint64(1<<12), -1
						if translated {
							steps, event = m.e.Run(testCPU, testRegs, fresh)
						}
						if event < 0 {
							event = ref.Run(testCPU, testRegs, steps)
						}
						if event != 0 && event != EvBudget {
							over <- event
							return
						}
					}
					over <- 0
				}()
				lost, rounds := mmutest.Releases(t, unsafe.Pointer(&data[0]), n, mmutest.Word(&data[0x40]), mmutest.Word(&data[0x80]), d)
				stop.Store(true)
				if event := <-over; event != 0 {
					t.Fatalf("event %d at %#x", event, m.pc())
				}
				if lost != 0 {
					t.Errorf("%d of %d stores released the lock twice", lost, rounds)
				}
			})
		}
	}
}
