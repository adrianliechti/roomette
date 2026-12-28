//go:build arm64 || amd64

package x64

import (
	"bytes"
	"math"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/adrianliechti/roomette/internal/host"
)

func callNative(code, cpu, regs, data uintptr) (event, host uint64)

// TestNative runs a guest's code through the way in for the kernel's code
// (CPU.Native), and Run where that leaves something to Run, as the kernel's
// cpu_x64_run does; and the same code on the interpreter alone. Both are to
// end up with the same: events, registers, budgets, counts and memory. On
// a CPU of several the way in takes the CPU's lock, and leaves the run to
// Go while another holds it, while the CPU has asks, and while a CPU waits
// to run alone.
func TestNative(t *testing.T) {
	for _, exact := range []bool{false, true} {
		exactFlags(t, exact)
		for _, several := range []bool{false, true} {
			testNative(t, several)
		}
	}
}

func testNative(t *testing.T, several bool) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	ref, refMem, refRegs := testCPU(t)
	var gate host.Gate
	var alone atomic.Int32
	gate.Alone = &alone
	if several {
		c.Share()
		ref.Share()
		if code, _ := c.Native(); code != 0 {
			t.Fatal("native code for a CPU of several without its lock")
		}
		c.SetGate(&gate)
	}
	code := map[uint64][]byte{
		0x0: {
			0x48, 0x01, 0xd8, // add rax, rbx
			0x48, 0x89, 0x02, // mov [rdx], rax
			0x0f, 0x05, // syscall
			0x48, 0x83, 0xe8, 0x01, // sub rax, 1
			0xf2, 0x48, 0x0f, 0x2a, 0xc0, // cvtsi2sd xmm0, rax
			0xf2, 0x0f, 0x5e, 0xc1, // divsd xmm0, xmm1
			0x0f, 0x05, // syscall
			0xe9, 0xe4, 0x0f, 0x00, 0x00, // jmp 0x1000
		},
		0x1000: {
			0x48, 0x83, 0xc0, 0x03, // add rax, 3
			0x0f, 0x05, // syscall
			0x48, 0xff, 0xc6, // inc rsi
			0xb9, 0x50, 0x00, 0x00, 0x00, // mov ecx, 80
			0xff, 0xc9, // loop: dec ecx
			0x75, 0xfc, // jnz loop
			0xe9, 0xe9, 0xef, 0xff, 0xff, // jmp 0
		},
	}
	for at, b := range code {
		copy(m.page[at>>12][at&0xfff:], b)
		copy(refMem.page[at>>12][at&0xfff:], b)
	}
	for _, x := range []*registers{r, refRegs} {
		x.gpr[0], x.gpr[3], x.gpr[2] = 1, 5, 2*4096+8
		putFloat64(x.zmm[1][:], 3)
	}
	// The word of pending interrupts, at 64.
	le.PutUint64(c.ram[16:], 64)
	le.PutUint64(ref.ram[16:], 64)

	var natively, later, turned uint64
	var events [2]uint64 // natively: EvBudget, syscall
	budgets := []uint64{1 << 20, 1000, 37, 5}
	for b := uint64(64); b < 200; b++ {
		budgets = append(budgets, b)
	}
	const rounds = 40
	for _, budget := range budgets {
		for round := range rounds {
			le.PutUint64(c.ram[24:], budget)
			le.PutUint64(ref.ram[24:], budget)
			if round == 7 {
				// One that is pending is Run's.
				le.PutUint32(c.ram[64:], 1)
				le.PutUint32(ref.ram[64:], 1)
			}
			// What keeps the kernel's code from running the guest's.
			why := round % 20
			switch {
			case !several:
			case why == 5:
				gate.Lock() // another CPU's
			case why == 10:
				gate.Asked.Store(true)
			case why == 15:
				alone.Store(1)
			}
			var got uint64
			native, data := c.Native()
			if native == 0 {
				t.Fatal("no way in")
			}
			event, host := callNative(native, 0, 128, data)
			if several {
				switch {
				case why == 5 || why == 10 || why == 15:
					if host == 0 || c.eng.pending || gate.Held {
						t.Fatalf("budget %d, round %d: ran while kept from it", budget, round)
					}
					if why != 5 && !gate.TryLock() {
						t.Fatalf("budget %d, round %d: the lock left held", budget, round)
					}
					gate.Unlock()
					gate.Asked.Store(false)
					alone.Store(0)
					turned++
				case host == 0 || !gate.Held:
					if !gate.TryLock() {
						t.Fatalf("budget %d, round %d: the lock left held", budget, round)
					}
					gate.Unlock()
				case gate.TryLock():
					t.Fatalf("budget %d, round %d: Held, and the lock not", budget, round)
				}
			}
			switch {
			case host == 0:
				got = event
				natively++
				events[min(event, 1)]++
			default:
				if c.eng.pending {
					later++
				}
				// As the host's goroutine for the CPU does.
				if several && !gate.Held {
					gate.Lock()
				}
				gate.Held = false
				got = c.Run(0, 128)
				if several {
					gate.Unlock()
				}
			}
			want := ref.Run(0, 128)
			after, wanted := *r, *refRegs
			if !ExactFlags {
				// They are dead where the budget ends before the first ADD.
				after.flags |= ArithmeticFlags
				wanted.flags |= ArithmeticFlags
			}
			if got != want || after != wanted || !bytes.Equal(c.ram[24:64], ref.ram[24:64]) || m.page != refMem.page {
				t.Fatalf("budget %d, round %d: event %d rip %#x rax %#x rcx %#x r11 %#x left %d count %d mxcsr %#x, want %d rip %#x rax %#x rcx %#x r11 %#x left %d count %d mxcsr %#x",
					budget, round, got, r.rip, r.gpr[0], r.gpr[1], r.gpr[11], le.Uint64(c.ram[24:]), le.Uint64(c.ram[32:]), r.mxcsr,
					want, refRegs.rip, refRegs.gpr[0], refRegs.gpr[1], refRegs.gpr[11], le.Uint64(ref.ram[24:]), le.Uint64(ref.ram[32:]), refRegs.mxcsr)
			}
			le.PutUint32(c.ram[64:], 0)
			le.PutUint32(ref.ram[64:], 0)
		}
	}
	t.Logf("several %v: %d of %d runs natively (%d ends of the budget), %d left to Run after translated code ran, %d kept from it; %d SYSCALLs in the engine", several, natively, len(budgets)*rounds, events[0], later, turned, c.eng.stats.Syscalls)
	// On an x86-64 host the end of the budget is a fault, which is Run's.
	if events[0] == 0 && runtime.GOARCH == "arm64" || events[1] == 0 || later == 0 || c.eng.stats.Native != natively {
		t.Fatalf("%d runs natively (the engine counted %d), %d later", natively, c.eng.stats.Native, later)
	}
}

func putFloat64(b []byte, f float64) { le.PutUint64(b, math.Float64bits(f)) }
