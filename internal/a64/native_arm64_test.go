package a64

import (
	"encoding/binary"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/adrianliechti/roomette/internal/host"
)

func callNative(code, cpu, regs, data uintptr) (event, host uint64)

// TestNative runs a guest's loop of system calls through the way in for
// the kernel's code (Native), Run where it leaves the rest to Run, and
// the same through Run alone: the registers, the counts and the events
// have to be the same after each. On a CPU of several the way in takes the
// CPU's lock, and leaves the run to Go while another holds it, while the
// CPU has asks, and while a CPU waits to run alone.
func TestNative(t *testing.T) {
	for _, several := range []bool{false, true} {
		testNative(t, several)
	}
}

func testNative(t *testing.T, several bool) {
	prog := []uint32{
		0x91000400, // loop: add x0, x0, #1
		0x8b00016b, // add x11, x11, x0: a register in the state
		0x910010e7, // add x7, x7, #4: and another
		0xf8217840, // str x0, [x2, x1, lsl #3]: a page that the table may not have yet
		0x91000421, // add x1, x1, #1
		0x92402021, // and x1, x1, #0x1ff: into the next page, and back
		0x9e670000, // fmov d0, x0
		0x1e602800, // fadd d0, d0, d0
		0xd4000001, // svc #0
		0x17fffff7, // b loop
	}
	setup := func() *machine {
		m := newMachine(t)
		m.e.PGD = testPGD
		for p := uint64(1); p < 2; p++ {
			m.mapPage(dataVA+p<<12, pteR|pteW|pteD)
		}
		at := m.phys(codeVA)
		for i, w := range prog {
			binary.LittleEndian.PutUint32(m.ram[at+4*uint64(i):], w)
		}
		m.ref = NewInterpreter(m.ram, m.e)
		if several {
			m.ref.Share()
		}
		m.setReg(2, dataVA+0x800)
		m.setReg(11, 5)
		binary.LittleEndian.PutUint64(m.ram[testRegs+RegPC:], codeVA)
		return m
	}
	// What the kernel sees after each event: the registers, its CPU's
	// budget, count and event.
	seen := func(m *machine) []byte {
		return slices.Concat(m.ram[testRegs:][:regsFrame], m.ram[testCPU+CPUBudget:][:16], m.ram[testCPU+CPUEvent:][:24])
	}
	// What the host does for the kernel's import (native.run): the engine,
	// and the reference where it leaves steps to it, until an event; the
	// engine first if the kernel's code left it at an exit.
	hostRun := func(m *machine) uint64 {
		budget := func() uint64 { return binary.LittleEndian.Uint64(m.ram[testCPU+CPUBudget:]) }
		for {
			limit := budget()
			if m.e.Pending() || limit != 0 && limit <= 1<<63-1 {
				steps, event := m.e.Run(testCPU, testRegs, false)
				if event >= 0 {
					return uint64(event)
				}
				limit = steps
			}
			if event := m.ref.Run(testCPU, testRegs, limit); event != 0 || budget() == 0 {
				return uint64(event)
			}
		}
	}
	for _, budget := range []uint64{1 << 20, 1000, 37, 5} {
		ref, m := setup(), setup()
		var gate host.Gate
		var alone atomic.Int32
		gate.Alone = &alone
		if code, _ := m.e.Native(); several && code != 0 {
			t.Fatal("native code for a CPU of several without its lock")
		}
		if several {
			m.e.SetGate(&gate)
		}
		code, data := m.e.Native()
		if code == 0 {
			t.Fatal("no native code")
		}
		var natives, pendings, turned int
		for round := range 600 {
			for _, x := range []*machine{ref, m} {
				if binary.LittleEndian.Uint64(x.ram[testCPU+CPUBudget:]) == 0 {
					binary.LittleEndian.PutUint64(x.ram[testCPU+CPUBudget:], budget)
				}
			}
			want := hostRun(ref)
			// What keeps the kernel's code from running the guest's.
			why := round % 40
			switch {
			case !several:
			case why == 10:
				gate.Lock() // another CPU's
			case why == 20:
				gate.Asked.Store(true)
			case why == 30:
				alone.Store(1)
			}
			event, host := callNative(code, testCPU, testRegs, data)
			if several {
				switch {
				case why == 10 || why == 20 || why == 30:
					if host == 0 || m.e.Pending() || gate.Held {
						t.Fatalf("budget %d, round %d: ran while kept from it", budget, round)
					}
					if why != 10 && !gate.TryLock() {
						t.Fatalf("budget %d, round %d: the lock left held", budget, round)
					}
					gate.Unlock()
					gate.Asked.Store(false)
					alone.Store(0)
					turned++
				case host == 0 || !gate.Held:
					// The lock is given up.
					if !gate.TryLock() {
						t.Fatalf("budget %d, round %d: the lock left held", budget, round)
					}
					gate.Unlock()
				case gate.TryLock():
					t.Fatalf("budget %d, round %d: Held, and the lock not", budget, round)
				}
			}
			if host == 0 {
				natives++
			} else {
				if m.e.Pending() {
					pendings++
				}
				// As the host's goroutine for the CPU does.
				if several && !gate.Held {
					gate.Lock()
				}
				gate.Held = false
				event = hostRun(m)
				if several {
					gate.Unlock()
				}
			}
			if event != uint64(want) {
				t.Fatalf("budget %d, round %d: event %d, want %d", budget, round, event, want)
			}
			if a, b := seen(m), seen(ref); !slices.Equal(a, b) {
				for i := 0; i < len(a); i += 8 {
					if !slices.Equal(a[i:i+8], b[i:i+8]) {
						t.Errorf("budget %d, round %d: at %d: %#x, want %#x", budget, round, i, a[i:i+8], b[i:i+8])
					}
				}
				t.FailNow()
			}
		}
		// The monitor, through the way in for the kernel's import that
		// clears it.
		clear, cdata := m.e.NativeClear()
		m.e.st.pre[slotExcl] = 0x1234
		if _, host := callNative(clear, 0, 0, cdata); host != 0 || m.e.st.pre[slotExcl] != noPage {
			t.Errorf("budget %d: the monitor is %#x after NativeClear", budget, m.e.st.pre[slotExcl])
		}
		t.Logf("several %v, budget %d: %d of 600 natively, %d left to Run at an exit, %d kept from it; %d events, %d natively", several, budget, natives, pendings, turned, m.e.Stats.Events, m.e.Stats.Native)
		if natives < 200 || m.e.Stats.Native != uint64(natives) {
			t.Errorf("budget %d: %d of 600 natively (%d counted)", budget, natives, m.e.Stats.Native)
		}
	}
}

// BenchmarkNative is a system call's way through the engine, from the
// kernel's code back to it: the entry, a block to the next SVC, the exit.
func BenchmarkNative(b *testing.B) {
	m := newMachine(b)
	m.e.PGD = testPGD
	at := m.phys(codeVA)
	for i, w := range []uint32{
		0x91000400, // loop: add x0, x0, #1
		0xd4000001, // svc #0
		0x17fffffe, // b loop
	} {
		binary.LittleEndian.PutUint32(m.ram[at+4*uint64(i):], w)
	}
	m.ref = NewInterpreter(m.ram, m.e)
	binary.LittleEndian.PutUint64(m.ram[testRegs+RegPC:], codeVA)
	binary.LittleEndian.PutUint64(m.ram[testCPU+CPUBudget:], 1<<40)
	for range 3 {
		if _, event := m.e.Run(testCPU, testRegs, false); event != EvSyscall {
			b.Fatalf("event %d", event)
		}
	}
	code, data := m.e.Native()
	for b.Loop() {
		if event, host := callNative(code, testCPU, testRegs, data); host != 0 || event != EvSyscall {
			b.Fatalf("event %d, host %d", event, host)
		}
	}
}
