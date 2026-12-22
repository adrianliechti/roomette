//go:build arm64 || amd64

package roomette

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/x64"
)

const hostIsAMD64 = runtime.GOARCH == "amd64"

// Direct stores do not go through the translators' code-page watchers.
// Until a backend can coordinate them across CPUs, execute on one CPU
// and discard the other architecture's translations at each handover.
type directCPU struct {
	vcpu              accel.VCPU
	ctx               context.Context
	supportedFeatures uint64
	ranTranslated     bool
	resetTranslator   func()
}

func checkAccelerator(cpus int) error {
	switch {
	case cpus != 1:
		return errors.New("roomette: an accelerator requires one CPU")
	case os.Getenv("ROOMETTE_NATIVE") == "0":
		return errors.New("roomette: an accelerator conflicts with ROOMETTE_NATIVE=0")
	case os.Getenv("ROOMETTE_NATIVE_STATS") != "":
		return errors.New("roomette: an accelerator conflicts with ROOMETTE_NATIVE_STATS")
	case os.Getenv("ROOMETTE_MIRROR") == "1":
		return errors.New("roomette: an accelerator conflicts with ROOMETTE_MIRROR=1")
	}
	return nil
}

// Only the foreign ISA needs a translator. Both interpreters remain
// available for unsupported instructions, single steps and unusual frames.
func (n *userCPU) enableDirect() {
	d := &directCPU{}
	n.direct = d
	if hostIsAMD64 {
		if n.arm64JIT != nil {
			d.resetTranslator = n.arm64JIT.Reset
		}
	} else {
		code := x64.NewCode(false)
		n.amd64.ShareCode(code)
		n.amd64.EnableNative()
		n.arm64.SetForeign(n.amd64.Stored)
		d.resetTranslator = code.Reset
	}
}

// open runs on the vCPU's locked thread after the kernel ABI check. The
// returned function runs there too, even on proc_exit and cancellation.
func (d *directCPU) open(ctx context.Context, backend accel.Backend, m *machine, id int) (func() error, error) {
	features := a64.SupportedISA
	if hostIsAMD64 {
		features = x64.SupportedISA
	}
	cfg := accel.Config{
		Arch:       runtime.GOARCH,
		CPUs:       1,
		ABIVersion: accel.ABIVersion,
		Features:   features,
		Memory:     slices.Clip(m.mem),
		ClockNS:    m.monotonic,
	}
	vm, err := backend(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open VM: %w", err)
	}
	if vm == nil {
		return nil, errors.New("backend returned a nil VM")
	}
	d.supportedFeatures = features & vm.SupportedFeatures()
	vcpu, err := vm.NewVCPU(id)
	if err == nil && vcpu == nil {
		err = errors.New("backend returned a nil vCPU")
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create vCPU %d: %w", id, err), vm.Close())
	}
	d.ctx, d.vcpu = ctx, vcpu
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		vcpu.Interrupt()
	})
	return func() error {
		if !stop() {
			<-interrupted
		}
		return errors.Join(vcpu.Close(), vm.Close())
	}, nil
}

func (n *userCPU) amd64Features() uint64 {
	if n.direct != nil && hostIsAMD64 {
		return n.direct.supportedFeatures
	}
	return x64.SupportedISA
}

// runner binds a kernel import once. The default path calls the software
// CPU directly, with no backend probe or extra check on each guest entry.
func (n *userCPU) runner(amd64 bool, fail func(error)) func(cpu, regs uint64) uint64 {
	run := n.runARM64
	if amd64 {
		run = n.runAMD64
	}
	if n.direct == nil {
		return run
	}
	if amd64 != hostIsAMD64 {
		return func(cpu, regs uint64) uint64 {
			n.direct.ranTranslated = true
			return run(cpu, regs)
		}
	}
	return func(cpu, regs uint64) uint64 {
		event, err := n.runDirect(cpu, regs)
		if err != nil {
			fail(err)
		}
		return event
	}
}

func (n *userCPU) interpretHostISA(cpu, regs, limit uint64) uint64 {
	if hostIsAMD64 {
		return uint64(n.amd64.Interpret(cpu, regs, limit, nil, nil))
	}
	return uint64(n.arm64.Run(cpu, regs, limit))
}

// runDirect owns the kw_cpu event and counters. The backend only writes
// the register frame. Guest system calls always return to Linux.
func (n *userCPU) runDirect(cpu, regs uint64) (uint64, error) {
	d := n.direct
	if d.ranTranslated {
		// Direct stores can change translated code, and translated programs
		// may have reused pages still mapped by the backend.
		if d.resetTranslator != nil {
			d.resetTranslator()
		}
		if err := d.vcpu.Flush(accel.Invalidation{AllSpaces: true}); err != nil {
			return 0, fmt.Errorf("reset mappings: %w", err)
		}
		d.ranTranslated = false
	}
	state := n.ram[cpu:][:64]
	irq := n.irqWord(cpu)
	entry := accel.Entry{
		CPUOffset:       cpu,
		RegistersOffset: regs,
		Space:           n.addressSpace(cpu),
		Features:        n.arm64.ISA(),
	}
	if hostIsAMD64 {
		entry.Features = n.amd64.ISA()
	}
	for {
		if err := d.ctx.Err(); err != nil {
			return 0, err
		}
		if n.pending(irq) {
			return n.interrupted(cpu), nil
		}
		entry.Budget = binary.LittleEndian.Uint64(state[a64.CPUBudget:])
		if entry.Budget <= 1 {
			return n.interpretHostISA(cpu, regs, entry.Budget), nil
		}
		n.arm64.ClearReservation()
		exit, err := d.vcpu.Run(entry)
		if err != nil {
			return 0, fmt.Errorf("run: %w", err)
		}
		remaining, err := recordExit(state, entry.Budget, exit)
		if err != nil {
			return 0, err
		}
		switch exit.Reason {
		case accel.TimeSliceExpired:
			return a64.EvBudget, nil
		case accel.Syscall:
			return a64.EvSyscall, nil
		case accel.PageFault:
			// Report copy-on-write to Linux immediately. Replaying an
			// exclusive store after losing its reservation can livelock.
			// If Linux permits the access but the backend cannot map it,
			// let the interpreter run it with Linux's permissions.
			if _, ok := entry.Space.Translate(n.ram, exit.Address, exit.Access); !ok {
				return faultEvent, nil
			}
			fallthrough
		case accel.InterpretSlice:
			return n.interpretHostISA(cpu, regs, remaining), nil
		case accel.InterpretOne:
			if event := n.interpretHostISA(cpu, regs, 1); event != a64.EvBudget {
				return event, nil
			}
		}
	}
}

const faultEvent = 2 // KW_EV_FAULT in kw_emu.h

// recordExit validates a backend result before updating Linux's CPU state.
// A hardware timer can bound a slice without counting retired instructions.
func recordExit(state []byte, budget uint64, exit accel.Exit) (uint64, error) {
	used := exit.Retired
	if used > budget {
		return 0, fmt.Errorf("retired %d instructions with a budget of %d", used, budget)
	}
	var kind uint32
	switch exit.Reason {
	case accel.Syscall:
		kind, used = a64.EvSyscall, max(1, used)
	case accel.TimeSliceExpired:
		used = budget
	case accel.PageFault:
		if exit.Access > accel.Execute {
			return 0, fmt.Errorf("invalid fault access %d", exit.Access)
		}
		kind = faultEvent
	case accel.InterpretOne, accel.InterpretSlice:
	default:
		return 0, fmt.Errorf("invalid exit reason %d", exit.Reason)
	}
	le := binary.LittleEndian
	remaining := budget - used
	le.PutUint64(state[a64.CPUBudget:], remaining)
	le.PutUint64(state[a64.CPUICount:], le.Uint64(state[a64.CPUICount:])+used)
	event := state[a64.CPUEvent:64]
	clear(event)
	le.PutUint32(event, kind)
	if kind == faultEvent {
		le.PutUint32(event[4:], uint32(exit.Access))
		le.PutUint64(event[8:], exit.Address)
	}
	return remaining, nil
}
