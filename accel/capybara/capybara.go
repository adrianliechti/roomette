// Package capybara runs Linux user code on Capybara OS using its shadow
// page tables. The Go target is linux because Capybara implements that
// syscall ABI. Only an explicit call to Open probes the private syscall.
package capybara

import (
	"context"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
)

// Capybara's kernel/shadow.go implements this ABI. Version 1 accepts the
// register frames defined by version 7 of the Roomette kernel ABI.
const (
	sysShadow     = 0x4342
	shadowVersion = 0x43420001
	frameVersion  = 7

	shadowProbe = 0
	shadowRun   = 1
	shadowFlush = 2

	exitTimer        = 0
	exitSyscall      = 1
	exitReadFault    = 2
	exitWriteFault   = 3
	exitExecFault    = 4
	exitInterpretOne = 5
)

// Open implements accel.Backend for one ARM64 or AMD64 CPU.
func Open(ctx context.Context, cfg accel.Config) (accel.VM, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Arch != runtime.GOARCH || cfg.ABIVersion != frameVersion || cfg.CPUs != 1 {
		return nil, fmt.Errorf("capybara: %s, ABI %d, %d CPUs: %w", cfg.Arch, cfg.ABIVersion, cfg.CPUs, accel.ErrUnavailable)
	}
	version, _, errno := shadowCall(shadowProbe, 0, 0, 0, 0, 0)
	if errno != 0 || version != shadowVersion {
		return nil, fmt.Errorf("capybara: shadow MMU version %#x required: %w", shadowVersion, accel.ErrUnavailable)
	}
	const pageSize = 4096
	if len(cfg.Memory) == 0 || uint64(len(cfg.Memory)) > 1<<32 || len(cfg.Memory)%pageSize != 0 ||
		uintptr(unsafe.Pointer(&cfg.Memory[0]))%pageSize != 0 {
		return nil, fmt.Errorf("capybara: need page-aligned memory up to 4 GiB")
	}
	return &vm{ram: cfg.Memory, features: supportedFeatures(cfg.Features)}, nil
}

type vm struct {
	ram      []byte
	features uint64
}

func (v *vm) SupportedFeatures() uint64 { return v.features }

func (v *vm) NewVCPU(id int) (accel.VCPU, error) {
	if id != 0 {
		return nil, fmt.Errorf("capybara: invalid vCPU %d", id)
	}
	return &vcpu{vm: v}, nil
}

func (v *vm) Close() error {
	v.ram = nil
	return nil
}

type vcpu struct {
	*vm
	generation uintptr
}

func (c *vcpu) Flush(change accel.Invalidation) error {
	if change.AllSpaces {
		// A new generation forces a fresh shadow root on the next entry.
		c.generation++
		return nil
	}
	_, _, errno := shadowCall(shadowFlush,
		uintptr(change.Space.PhysicalBase), uintptr(change.Space.PageTableRoot),
		uintptr(change.Start), uintptr(change.End), 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func (c *vcpu) Run(entry accel.Entry) (accel.Exit, error) {
	// Capybara cannot switch off individual CPU extensions for a task
	// that requested a narrower feature set.
	if entry.Features != c.features {
		return accel.Exit{Reason: accel.InterpretSlice}, nil
	}
	event, address, errno := shadowCall(shadowRun,
		uintptr(unsafe.Pointer(&c.ram[0])), uintptr(len(c.ram)),
		uintptr(entry.CPUOffset), uintptr(entry.RegistersOffset), c.generation)
	runtime.KeepAlive(c.ram)
	return decodeExit(event, address, errno)
}

func decodeExit(event, address uintptr, errno syscall.Errno) (accel.Exit, error) {
	if errno == syscall.ENOSYS {
		// A frame that Capybara cannot restore, such as x86 single-step.
		return accel.Exit{Reason: accel.InterpretSlice}, nil
	}
	if errno != 0 {
		return accel.Exit{}, errno
	}
	switch event {
	case exitTimer:
		return accel.Exit{Reason: accel.TimeSliceExpired}, nil
	case exitSyscall:
		return accel.Exit{Reason: accel.Syscall}, nil
	case exitReadFault, exitWriteFault, exitExecFault:
		return accel.Exit{Reason: accel.PageFault, Address: uint64(address), Access: accel.Access(event - exitReadFault)}, nil
	case exitInterpretOne:
		return accel.Exit{Reason: accel.InterpretOne}, nil
	}
	return accel.Exit{}, fmt.Errorf("capybara: unknown shadow MMU event %d", event)
}

// Capybara preempts every entry after at most one timer slice (1 ms).
func (*vcpu) Interrupt()   {}
func (*vcpu) Close() error { return nil }
