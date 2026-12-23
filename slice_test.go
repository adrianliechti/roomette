package roomette

import (
	"encoding/binary"
	"testing"

	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/settings"
	"github.com/adrianliechti/roomette/internal/x64"
)

// A slice whose rest does not cover the next translated block ends early,
// after at least one block, with the program where its code left it. A budget
// of one, with which Linux steps a traced task, runs exactly one instruction.
func TestSliceEnd(t *testing.T) {
	if !nativeAvailable() {
		t.Skip("no native tier on this host")
	}
	const (
		cpu, regs   = 0x1000, 0x2000
		root        = 0x10000
		code        = 0x400000
		physical    = 0x20000
		valid, exec = 1, 1<<1 | 1<<3 | 1<<4 | 1<<6 // read, execute, user, accessed
		block       = 64
	)
	le := binary.LittleEndian
	// Seven instructions, of which each of the first six adds one to the
	// first register.
	arm64 := []byte{}
	for range 6 {
		arm64 = le.AppendUint32(arm64, 0x91000400) // add x0, x0, #1
	}
	arm64 = le.AppendUint32(arm64, 0x17fffffa) // b to the start
	amd64 := []byte{}
	for range 6 {
		amd64 = append(amd64, 0x48, 0x83, 0xc0, 1) // add rax, 1
	}
	amd64 = append(amd64, 0xeb, 0xe6) // jmp to the start

	for _, arch := range []struct {
		name     string
		code     []byte
		pc, size uint64 // where the frame has it, and an instruction's size
		run      func(*userCPU) uint64
	}{
		{"arm64", arm64, a64.RegPC, 4, func(n *userCPU) uint64 { return n.runARM64(cpu, regs) }},
		{"amd64", amd64, 128, 4, func(n *userCPU) uint64 { return n.runAMD64(cpu, regs) }},
	} {
		t.Run(arch.name, func(t *testing.T) {
			ram := make([]byte, 16<<20)
			table := uint64(root)
			for level := 3; level >= 0; level-- {
				next, flags := table+0x1000, uint64(valid)
				if level == 0 {
					next, flags = physical, valid|exec
				}
				le.PutUint64(ram[table+(code>>(12+9*level)&511)*8:], next>>12<<10|flags)
				table = next
			}
			copy(ram[physical:], arch.code)
			le.PutUint64(ram[cpu+8:], root)
			le.PutUint64(ram[regs+arch.pc:], code)
			if arch.name == "amd64" {
				le.PutUint32(ram[regs+284:], 0x1f80) // MXCSR
				le.PutUint64(ram[regs+288:], 0xe7)   // XCR0
			}
			n, err := newUserCPU(ram, func() uint64 { return 0 }, nil, nil, settings.Get())
			if err != nil {
				t.Fatal(err)
			}
			defer n.close()
			n.amd64.SetISA(x64.SupportedISA)

			var retired uint64
			// slice runs with a budget and returns how many instructions
			// ran, by what they did.
			slice := func(budget uint64) uint64 {
				t.Helper()
				le.PutUint64(ram[cpu+a64.CPUBudget:], budget)
				if event := arch.run(n); event != a64.EvBudget {
					t.Fatalf("budget %d: event %d", budget, event)
				}
				if left := le.Uint64(ram[cpu+a64.CPUBudget:]); left != 0 {
					t.Fatalf("budget %d: %d left", budget, left)
				}
				at := (le.Uint64(ram[regs+arch.pc:]) - code) / arch.size
				adds := le.Uint64(ram[regs:])
				if at > 6 || adds%6 != at%6 {
					t.Fatalf("budget %d: at instruction %d after %d additions", budget, at, adds)
				}
				now := adds/6*7 + at
				if at == 6 {
					now = (adds/6-1)*7 + 6
				}
				ran := now - retired
				retired = now
				return ran
			}
			for range 20 {
				if ran := slice(1); ran != 1 {
					t.Fatalf("a step of %d instructions", ran)
				}
			}
			for budget := uint64(1000); budget < 1100; budget++ {
				if ran := slice(budget); ran > budget || ran+block < budget {
					t.Fatalf("a budget of %d ran %d instructions", budget, ran)
				}
				if ran := slice(1); ran != 1 {
					t.Fatalf("a step of %d instructions", ran)
				}
			}
			// The interpreter ran the 120 steps, and little else.
			interpreted := n.interpreted
			if arch.name == "amd64" {
				interpreted = retired - n.amd64.NativeInstructions
			}
			if interpreted > 200 {
				t.Errorf("%d instructions interpreted", interpreted)
			}
		})
	}
}
