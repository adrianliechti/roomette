//go:build arm64 || amd64

package roomette

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/accel/auto"
	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/settings"
	"github.com/adrianliechti/roomette/internal/x64"
)

const hostIsAMD64 = runtime.GOARCH == "amd64"

// Direct stores do not go through the translators' code-page watchers.
// Until a backend can coordinate them across CPUs, execute on one CPU
// and have the other architecture's translator look at its code again
// after each handover. The backend's mappings stay: Linux tells it of
// every one that changes, whatever runs meanwhile.
type directCPU struct {
	vm                accel.VM
	vcpu              accel.VCPU
	mu                sync.Mutex // of opened, for interrupt
	opened            bool
	ctx               context.Context
	supportedFeatures uint64
	ranDirect         bool   // since the translator last ran
	recheck           func() // of the translators, or nil
	switcher
	directLink
}

// openVM opens the VM that runs programs directly, or returns nil for a guest
// that the translators run alone. Without a request, of the program or in
// ROOMETTE_ACCEL, that is one for which no backend starts.
func openVM(ctx context.Context, backend accel.Backend, set settings.Settings, cpus int, m *machine) (accel.VM, error) {
	if set.Accel == settings.AccelOff {
		return nil, nil
	}
	requested := backend != nil || set.Accel != settings.AccelAuto
	conflict := checkAccelerator(cpus, len(m.mem), set)
	if conflict != nil && !requested {
		return nil, nil
	}
	if backend == nil {
		backend = auto.Open
	}
	vm, err := backend(ctx, accel.Config{
		Arch:       runtime.GOARCH,
		CPUs:       cpus,
		ABIVersion: accel.ABIVersion,
		Features:   hostISA(),
		Memory:     slices.Clip(m.mem),
		ClockNS:    m.monotonic,
	})
	if err != nil && !requested {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errors.Join(conflict, fmt.Errorf("roomette: accelerator: open VM: %w", err))
	}
	if vm != nil && conflict != nil { // not accel.None
		return nil, errors.Join(conflict, vm.Close())
	}
	return vm, nil
}

// maxDirectMemory is what every backend maps.
const maxDirectMemory = 4 << 30

// checkAccelerator says why no backend can run a guest.
func checkAccelerator(cpus, memory int, set settings.Settings) error {
	switch {
	case cpus != 1:
		return errors.New("roomette: an accelerator requires one CPU")
	case memory > maxDirectMemory:
		return errors.New("roomette: an accelerator requires a guest of up to 4 GiB of memory")
	case set.Interpret == settings.InterpretAll || set.Interpret == settings.InterpretMirror:
		return errors.New("roomette: an accelerator conflicts with ROOMETTE_DEBUG=interpret=" + set.Interpret)
	case set.Stats != 0:
		return errors.New("roomette: an accelerator conflicts with ROOMETTE_DEBUG=stats")
	}
	return nil
}

// hostISA is the features that programs of the host's architecture have.
func hostISA() uint64 {
	if hostIsAMD64 {
		return x64.SupportedISA
	}
	return a64.SupportedISA
}

// enableDirect prepares both translators for programs that run without
// their hearing of it: those of the other architecture always need one, and
// those of the host's while they are faster translated (switcher).
func (n *userCPU) enableDirect(vm accel.VM, set settings.Settings) {
	d := &directCPU{vm: vm, supportedFeatures: hostISA() & vm.SupportedFeatures(), recheck: func() {
		if n.arm64JIT != nil {
			n.arm64JIT.Recheck()
		}
		n.amd64.Recheck()
	}}
	d.on = !set.Direct && vm.CanSwitch()
	n.direct = d
}

// open creates the vCPU, on its locked thread. The returned function runs
// there too, even on proc_exit and cancellation.
func (d *directCPU) open(ctx context.Context, id int) (func() error, error) {
	vcpu, err := d.vm.NewVCPU(id)
	if err == nil && vcpu == nil {
		err = errors.New("backend returned a nil vCPU")
	}
	if err != nil {
		return nil, fmt.Errorf("create vCPU %d: %w", id, err)
	}
	d.ctx, d.vcpu = ctx, vcpu
	if v, ok := vcpu.(accel.NativeVCPU); ok {
		d.code, d.link = v.Native()
	}
	d.setOpen(true)
	stop := context.AfterFunc(ctx, d.interrupt)
	return func() error {
		stop()
		d.setOpen(false) // after an interrupt that is under way
		return vcpu.Close()
	}, nil
}

func (d *directCPU) setOpen(open bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.opened = open
}

// interrupt has user code return to Linux, which then looks at what the
// host has for it. Any goroutine calls it, at any time.
func (d *directCPU) interrupt() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.opened {
		d.vcpu.Interrupt()
	}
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
			n.direct.handOver()
			event := run(cpu, regs)
			n.direct.ranTranslated()
			return event
		}
	}
	return func(cpu, regs uint64) uint64 {
		event, err := n.runHostISA(cpu, regs, run)
		if err != nil {
			fail(err)
		}
		return event
	}
}

// handOver readies the translator to run code after a direct program.
func (d *directCPU) handOver() {
	d.disarm()
	if d.ranDirect && d.recheck != nil {
		d.recheck()
	}
	d.ranDirect = false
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
	d.ranDirect = true
	state := n.ram[cpu:][:64]
	irq := n.irqWord(cpu)
	entry := accel.Entry{
		CPUOffset:       cpu,
		RegistersOffset: regs,
		Space:           n.addressSpace(cpu),
		Features:        n.hostFeatures(),
	}
	for {
		// Native code may have left an exit of a run that it began.
		exited := d.link != nil && d.link.Exited != 0
		if err := d.ctx.Err(); err != nil {
			return 0, err
		}
		if !exited && n.pending(irq) {
			return n.interrupted(cpu), nil
		}
		entry.Budget = binary.LittleEndian.Uint64(state[a64.CPUBudget:])
		if entry.Budget <= 1 {
			return n.interpretHostISA(cpu, regs, entry.Budget), nil
		}
		n.arm64.ClearReservation()
		var start time.Time
		if d.on {
			start = time.Now()
		}
		exit, err := d.vcpu.Run(entry)
		if d.on {
			took := time.Since(start)
			if exited {
				took = d.ticks(d.link.Last)
			}
			d.exited(exit, took)
		}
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
