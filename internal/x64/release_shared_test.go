//go:build !race

package x64

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/mmu/mmutest"
)

func TestSharedSTOSUsesAccumulator(t *testing.T) {
	d := mmutest.Time(t)
	c, m, r := testCPU(t)
	c.Share()
	copy(m.page[0][:], []byte{0xf3, 0x48, 0xab}) // rep stosq
	page := m.page[2][:]
	var stop atomic.Bool
	over := make(chan struct{})
	go func() {
		defer close(over)
		for !stop.Load() {
			atomic.StoreUint64((*uint64)(unsafe.Pointer(&page[0])), 7)
		}
	}()
	defer func() { stop.Store(true); <-over }()
	const accumulator = 0x0123456789abcdef
	for end := time.Now().Add(d); time.Now().Before(end); {
		r.rip, r.gpr[0], r.gpr[1], r.gpr[7] = 0, accumulator, uint64(len(page)/8), 2*4096
		if ev := run(c, 1); ev != EvBudget {
			t.Fatalf("rep stosq returned event %d", ev)
		}
		for off := 8; off < len(page); off += 8 {
			if got := le.Uint64(page[off:]); got != accumulator {
				t.Fatalf("word %d = %#x, want accumulator %#x", off/8, got, uint64(accumulator))
			}
		}
	}
}

// A store that releases a lock releases it once, whether the interpreter
// makes it or translated code: another CPU of the guest that takes the
// lock when it sees the store keeps it (mmutest.Releases, with the test as
// that CPU). The interpreter's store was Go's copy once, which stores a
// byte twice on an x86-64 host, and two, four or eight on an ARM64 one:
// one time in some hundred thousand the second store came after the other
// CPU had taken the lock, and a spin lock of XCHG and a MOV let two
// threads in.
func TestStoreReleasesOnce(t *testing.T) {
	d := mmutest.Time(t)
	stores := map[int][]byte{
		1: {0xc6, 0x03, 0x00},                         // mov byte [rbx], 0
		2: {0x66, 0xc7, 0x03, 0x00, 0x00},             // mov word [rbx], 0
		4: {0xc7, 0x03, 0x00, 0x00, 0x00, 0x00},       // mov dword [rbx], 0
		8: {0x48, 0xc7, 0x03, 0x00, 0x00, 0x00, 0x00}, // mov qword [rbx], 0
	}
	for _, native := range []bool{false, true} {
		for _, n := range []int{1, 2, 4, 8} {
			t.Run(fmt.Sprintf("%d bytes, translated %v", n, native), func(t *testing.T) {
				m := &testMemory{}
				m.access = [5]uint8{5, 5, 3, 1, 3}
				// The lock at RBX, the count that asks for a release 64
				// bytes on, and what the release answers 128 bytes on.
				code := []byte{
					0x48, 0x8b, 0x43, 0x40, // top: mov rax, [rbx+0x40]
					0x48, 0x39, 0xd0, // cmp rax, rdx
					0x74, 0xf7, // je top
					0x48, 0x89, 0xc2, // mov rdx, rax
				}
				code = append(code, stores[n]...)
				code = append(code, 0x48, 0x89, 0x83, 0x80, 0x00, 0x00, 0x00) // mov [rbx+0x80], rax
				code = append(code, 0xeb, byte(-(len(code) + 2)))             // jmp top
				copy(m.page[0][:], code)
				c := New(make([]byte, 4096), m)
				c.Share()
				if native {
					c.EnableNative()
					if c.eng == nil || !c.eng.ready() {
						t.Skip("executable memory unavailable")
					}
				}
				defer c.Close()
				r := c.frame(128)
				r.flags, r.fpuCW, r.fpuTW, r.mxcsr, r.xcr0 = 0x202, 0x37f, 0xffff, 0x1f80, taskXCR0()
				r.gpr[gRBX] = dataAt
				data := m.page[dataAt>>12][:]
				var stop atomic.Bool
				over := make(chan uint64)
				go func() {
					for !stop.Load() {
						if ev := run(c, 1<<12); ev != EvBudget {
							over <- ev
							return
						}
					}
					over <- EvBudget
				}()
				lost, rounds := mmutest.Releases(t, unsafe.Pointer(&data[0]), n, mmutest.Word(&data[0x40]), mmutest.Word(&data[0x80]), d)
				stop.Store(true)
				if ev := <-over; ev != EvBudget {
					t.Fatalf("event %d at %#x", ev, r.rip)
				}
				if lost != 0 {
					t.Errorf("%d of %d stores released the lock twice", lost, rounds)
				}
			})
		}
	}
}
