//go:build arm64 || amd64

package roomette

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/mmu"
	"github.com/adrianliechti/roomette/internal/settings"
	"github.com/adrianliechti/roomette/internal/x64"
)

// A backend that leaves all instructions to Roomette, unless the test
// supplies a particular exit. It needs no host hypervisor or privileges.
type testVM struct {
	cpu                 testVCPU
	config              accel.Config
	createErr, closeErr error
	closed              bool
}

type testVCPU struct {
	run                  func(accel.Entry) (accel.Exit, error)
	interrupt            func()
	flushErr, closeErr   error
	closed               bool
	runs, ranges, resets int
	interrupts           atomic.Int32
}

func (v *testVM) open(ctx context.Context, cfg accel.Config) (accel.VM, error) {
	v.config = cfg
	return v, nil
}

func (v *testVM) CanSwitch() bool { return false }

func (v *testVM) SupportedFeatures() uint64 {
	if hostIsAMD64 {
		return v.config.Features &^ x64.V4ISA
	}
	return v.config.Features &^ a64.IsaSVE
}

func (v *testVM) NewVCPU(id int) (accel.VCPU, error) {
	if id != 0 {
		return nil, fmt.Errorf("unexpected CPU %d", id)
	}
	if v.createErr != nil {
		return nil, v.createErr
	}
	return &v.cpu, nil
}

func (v *testVM) Close() error {
	if v.closed || v.createErr == nil && !v.cpu.closed {
		return errors.New("VM closed twice or before its CPU")
	}
	v.closed = true
	return v.closeErr
}

func (c *testVCPU) Run(entry accel.Entry) (accel.Exit, error) {
	c.runs++
	if c.run != nil {
		return c.run(entry)
	}
	return accel.Exit{Reason: accel.InterpretSlice}, nil
}

func (c *testVCPU) Flush(change accel.Invalidation) error {
	if change.AllSpaces {
		c.resets++
	} else if change.End > change.Start {
		c.ranges++
	} else {
		return fmt.Errorf("invalid flush %+v", change)
	}
	return c.flushErr
}

func (c *testVCPU) Interrupt() {
	c.interrupts.Add(1)
	if c.interrupt != nil {
		c.interrupt()
	}
}

func (c *testVCPU) Close() error {
	if c.closed {
		return errors.New("vCPU closed twice")
	}
	c.closed = true
	return c.closeErr
}

func acceleratorConfig(t *testing.T, open accel.Backend) Config {
	t.Helper()
	t.Setenv("ROOMETTE_ACCEL", "")
	t.Setenv("ROOMETTE_DEBUG", "")
	return Config{
		Kernel: Bundle, Accelerator: open, Memory: 128 << 20,
		InitFiles: map[string][]byte{
			"init":  []byte("#!/bin/busybox sh\n/probe\necho \" exit=$?\"\n/bin/busybox uname -m\nexec /bin/busybox poweroff -f\n"),
			"probe": amd64Probe,
		},
	}
}

func TestAcceleratorMixedGuest(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var vm testVM
	cfg := acceleratorConfig(t, vm.open)
	var console bytes.Buffer
	cfg.Console = &console
	vm.cpu.run = func(entry accel.Entry) (accel.Exit, error) {
		size := uint64(len(vm.config.Memory))
		if entry.Budget <= 1 || entry.Features&^vm.SupportedFeatures() != 0 ||
			entry.CPUOffset >= size || entry.RegistersOffset >= size {
			return accel.Exit{}, fmt.Errorf("invalid entry %+v", entry)
		}
		return accel.Exit{Reason: accel.InterpretSlice}, nil
	}
	err := Run(ctx, cfg)
	output := strings.ReplaceAll(console.String(), "\r", "")
	if err != nil || !strings.Contains(output, "x86_64 exit=42\naarch64\n") {
		t.Fatalf("mixed guest: %v\n%s", err, output)
	}
	got := vm.config
	if got.ABIVersion != accel.ABIVersion || got.Arch != runtime.GOARCH || got.CPUs != 1 ||
		got.Features == 0 || got.ClockNS == nil || int64(len(got.Memory)) != cfg.Memory || cap(got.Memory) != len(got.Memory) {
		t.Fatalf("unexpected config: %s ABI %d, %d CPUs, features %#x, memory %d/%d", got.Arch, got.ABIVersion, got.CPUs, got.Features, len(got.Memory), cap(got.Memory))
	}
	if !vm.closed || !vm.cpu.closed || vm.cpu.runs == 0 || vm.cpu.ranges == 0 || vm.cpu.interrupts.Load() == 0 {
		t.Fatalf("VM closed %t, CPU %+v", vm.closed, &vm.cpu)
	}
}

func TestAcceleratorConfig(t *testing.T) {
	for _, option := range []string{"CPUs", "interpret=all", "interpret=mirror", "stats=1"} {
		t.Run(option, func(t *testing.T) {
			// It has no CPU to close before the VM.
			vm := testVM{createErr: errors.New("no CPU")}
			cfg := acceleratorConfig(t, vm.open)
			if option == "CPUs" {
				cfg.CPUs = 2
			} else {
				t.Setenv("ROOMETTE_DEBUG", option)
			}
			if err := Run(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "accelerator") || !vm.closed {
				t.Fatalf("closed VM %t, returned %v", vm.closed, err)
			}
		})
	}
	t.Setenv("ROOMETTE_ACCEL", "maybe")
	if err := Run(t.Context(), Config{Kernel: Bundle}); err == nil || !strings.Contains(err.Error(), "ROOMETTE_ACCEL=maybe") {
		t.Errorf("a setting that does not exist: %v", err)
	}
}

// Who may do without a backend: nobody who asked for one.
func TestOpenVM(t *testing.T) {
	missing := func(context.Context, accel.Config) (accel.VM, error) { return nil, accel.ErrUnavailable }
	m := &machine{mem: make(ram, 64<<10)}
	auto := settings.Settings{Accel: settings.AccelAuto}
	on := settings.Settings{Accel: settings.AccelOn}
	off := settings.Settings{Accel: settings.AccelOff}
	stats := settings.Settings{Accel: settings.AccelAuto, Stats: 1}
	var vm testVM
	for _, c := range []struct {
		name         string
		backend      accel.Backend
		set          settings.Settings
		cpus         int
		opens, fails bool
	}{
		{"several CPUs", nil, auto, 2, false, false},
		{"statistics", nil, stats, 1, false, false},
		{"none", accel.None, auto, 1, false, false},
		{"none, several CPUs", accel.None, auto, 2, false, false},
		{"none, statistics", accel.None, stats, 1, false, false},
		{"named", vm.open, auto, 1, true, false},
		{"named, several CPUs", vm.open, auto, 2, false, true},
		{"named, unavailable", missing, auto, 1, false, true},
		{"named, off", vm.open, off, 1, false, false},
		{"on, unavailable", missing, on, 1, false, true},
		{"on, several CPUs", nil, on, 2, false, true},
	} {
		got, err := openVM(t.Context(), c.backend, c.set, c.cpus, m)
		if (got != nil) != c.opens || (err != nil) != c.fails {
			t.Errorf("%s: %v, %v", c.name, got, err)
		}
	}
}

func TestCheckAccelerator(t *testing.T) {
	if err := checkAccelerator(1, maxDirectMemory, settings.Settings{}); err != nil {
		t.Error(err)
	}
	if checkAccelerator(1, maxDirectMemory+64<<10, settings.Settings{}) == nil {
		t.Error("a guest with more memory than backends map")
	}
}

func TestAcceleratorErrors(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	for _, stage := range []string{"open", "create", "run", "flush", "close"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			var vm testVM
			cfg := acceleratorConfig(t, vm.open)
			want := errors.New(stage)
			release := errors.New("release VM")
			vm.closeErr = release
			switch stage {
			case "open":
				want = accel.ErrUnavailable
				cfg.Accelerator = func(context.Context, accel.Config) (accel.VM, error) {
					return nil, want
				}
			case "create":
				vm.createErr = want
			case "run":
				vm.cpu.run = func(accel.Entry) (accel.Exit, error) { return accel.Exit{}, want }
			case "flush":
				vm.cpu.flushErr = want
			case "close":
				vm.cpu.closeErr = want
			}
			err := Run(ctx, cfg)
			opened := stage != "open"
			if !errors.Is(err, want) || errors.Is(err, release) != opened ||
				vm.closed != opened || vm.cpu.closed != (opened && stage != "create") {
				t.Fatalf("Run returned %v, closed VM %t and CPU %t", err, vm.closed, vm.cpu.closed)
			}
		})
	}
}

func TestAcceleratorCancellation(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var vm testVM
	cfg := acceleratorConfig(t, vm.open)
	wake := make(chan struct{})
	returning := make(chan struct{})
	var running atomic.Bool
	var interrupted bool
	vm.cpu.run = func(accel.Entry) (accel.Exit, error) {
		running.Store(true)
		cancel()
		select {
		case <-wake:
		case <-time.After(5 * time.Second):
			t.Error("Interrupt did not wake Run")
		}
		close(returning)
		return accel.Exit{}, errors.New("interrupted vCPU")
	}
	vm.cpu.interrupt = func() {
		if interrupted || !running.Load() {
			return // a device's, for Linux
		}
		close(wake)
		<-returning
		// Interrupt must finish before Close accesses the vCPU.
		if vm.cpu.closed {
			t.Error("closed while interrupting")
		}
		interrupted = true
	}
	if err := Run(ctx, cfg); !errors.Is(err, context.Canceled) || !interrupted || !vm.closed || !vm.cpu.closed {
		t.Fatalf("canceled guest: %v, interrupted %t, closed VM %t and CPU %t", err, interrupted, vm.closed, vm.cpu.closed)
	}
}

// directFixture gives the interpreter a NOP followed by a system call.
// The code page is readable and executable but a write must fault.
func directFixture(t *testing.T) (*userCPU, *testVCPU) {
	t.Helper()
	const page = 4096
	ram := make([]byte, 7*page)
	le := binary.LittleEndian
	le.PutUint64(ram[8:], 2*page)
	le.PutUint64(ram[a64.CPUBudget:], 10)
	le.PutUint64(ram[a64.CPUICount:], 30)
	for i := 2; i <= 4; i++ {
		le.PutUint64(ram[i*page:], uint64((i+1)<<10|mmu.V))
	}
	le.PutUint64(ram[5*page+8:], 6<<10|mmu.V|mmu.U|mmu.A|mmu.X|mmu.R)
	if hostIsAMD64 {
		le.PutUint64(ram[page+128:], page)
		copy(ram[6*page:], []byte{0x90, 0x0f, 0x05})
	} else {
		le.PutUint64(ram[page+a64.RegPC:], page)
		le.PutUint32(ram[6*page:], 0xd503201f)
		le.PutUint32(ram[6*page+4:], 0xd4000001)
	}
	cpu := &testVCPU{}
	arm := a64.NewInterpreter(ram, nil)
	user := &userCPU{
		ram: ram, arm64: arm, amd64: x64.New(ram, arm.Space()),
		direct: &directCPU{ctx: t.Context(), vcpu: cpu},
	}
	t.Cleanup(user.close)
	return user, cpu
}

func TestDirectExits(t *testing.T) {
	for _, test := range []struct {
		name           string
		exit           accel.Exit
		event, retired uint64
	}{
		{"syscall", accel.Exit{Reason: accel.Syscall}, a64.EvSyscall, 1},
		{"counted", accel.Exit{Reason: accel.Syscall, Retired: 7}, a64.EvSyscall, 7},
		{"timer", accel.Exit{Reason: accel.TimeSliceExpired}, a64.EvBudget, 10},
		{"write fault", accel.Exit{Reason: accel.PageFault, Access: accel.Write, Address: 4097, Retired: 1}, faultEvent, 1},
		{"absent", accel.Exit{Reason: accel.PageFault, Access: accel.Execute, Address: 8192}, faultEvent, 0},
		{"valid page", accel.Exit{Reason: accel.PageFault, Access: accel.Execute, Address: 4096}, a64.EvSyscall, 2},
		{"interpret slice", accel.Exit{Reason: accel.InterpretSlice}, a64.EvSyscall, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			user, cpu := directFixture(t)
			cpu.run = func(accel.Entry) (accel.Exit, error) { return test.exit, nil }
			state := user.ram[:64]
			event := state[a64.CPUEvent:]
			for i := range event {
				event[i] = 0xff
			}
			got, err := user.runDirect(0, 4096)
			le := binary.LittleEndian
			if err != nil || got != test.event || uint64(le.Uint32(event)) != got ||
				le.Uint64(state[a64.CPUBudget:]) != 10-test.retired || le.Uint64(state[a64.CPUICount:]) != 30+test.retired {
				t.Fatalf("event %d, error %v, state %x", got, err, state)
			}
			if got == faultEvent && (le.Uint32(event[4:]) != uint32(test.exit.Access) || le.Uint64(event[8:]) != test.exit.Address || le.Uint64(event[16:]) != 0) {
				t.Fatalf("wrong fault record %x", event)
			}
		})
	}
}

func TestDirectStepAndHandover(t *testing.T) {
	user, cpu := directFixture(t)
	var rechecks int
	user.direct.recheck = func() { rechecks++ }
	user.direct.handOver() // from nothing
	cpu.run = func(entry accel.Entry) (accel.Exit, error) {
		if cpu.runs == 1 {
			return accel.Exit{Reason: accel.InterpretOne}, nil
		}
		if entry.Budget != 9 {
			t.Fatalf("entry %+v", entry)
		}
		return accel.Exit{Reason: accel.InterpretSlice}, nil
	}
	if got, err := user.runDirect(0, 4096); err != nil || got != a64.EvSyscall || cpu.runs != 2 || binary.LittleEndian.Uint64(user.ram[a64.CPUBudget:]) != 8 {
		t.Fatalf("single step returned %d, %v after %d runs", got, err, cpu.runs)
	}
	// Only the first of the translator's runs after it looks at its code
	// again. The backend's mappings stay.
	for range 2 {
		user.direct.handOver()
		if rechecks != 1 || cpu.resets != 0 {
			t.Fatalf("%d rechecks of the translator, %d accelerator resets", rechecks, cpu.resets)
		}
	}
}

func TestDirectPendingAndSingleStep(t *testing.T) {
	user, cpu := directFixture(t)
	le := binary.LittleEndian
	le.PutUint64(user.ram[16:], 128)
	le.PutUint32(user.ram[128:], 1)
	if got, err := user.runDirect(0, 4096); got != interrupt || err != nil || cpu.runs != 0 {
		t.Fatalf("pending interrupt returned %d, %v after %d runs", got, err, cpu.runs)
	}
	le.PutUint32(user.ram[128:], 0)
	le.PutUint64(user.ram[a64.CPUBudget:], 1)
	if got, err := user.runDirect(0, 4096); got != a64.EvBudget || err != nil || cpu.runs != 0 || le.Uint64(user.ram[a64.CPUBudget:]) != 0 {
		t.Fatalf("single instruction returned %d, %v after %d runs", got, err, cpu.runs)
	}
}

func TestDirectInvalidExit(t *testing.T) {
	for _, exit := range []accel.Exit{
		{Reason: accel.Syscall, Retired: 11},
		{Reason: accel.PageFault, Access: 3},
		{Reason: 255},
	} {
		user, cpu := directFixture(t)
		cpu.run = func(accel.Entry) (accel.Exit, error) { return exit, nil }
		before := bytes.Clone(user.ram[:64])
		if _, err := user.runDirect(0, 4096); err == nil || !bytes.Equal(before, user.ram[:64]) {
			t.Errorf("accepted or committed invalid exit %+v", exit)
		}
	}
}
