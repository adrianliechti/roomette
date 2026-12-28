// Package capybara runs Linux user code on Capybara OS using its shadow
// page tables. The Go target is linux because Capybara implements that
// syscall ABI. Other kernels answer the private syscall with an error.
package capybara

import (
	"context"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
)

// Capybara's kernel/shadow.go implements this ABI. Version 3 accepts the
// register frames defined by version 7 of the Roomette kernel ABI, and
// answers reads of CTR_EL0 as the translator does.
const (
	sysShadow     = 0x4342
	shadowVersion = 0x43420003
	frameVersion  = 7

	shadowProbe = 0
	shadowOpen  = 1
	shadowRun   = 2
	// What programs see of the CPU, as bits. Kernels before it return an error.
	shadowFeatures = 3
	hidesCPUID     = 1
	// Programs read the CPU's own counter from now on. It returns what a
	// tick takes. Kernels without it, and ARM64's, return an error.
	shadowCounter = 4

	maxFlushes = 16
	flushAll   = ^uintptr(0)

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
	ram := uintptr(unsafe.Pointer(&cfg.Memory[0]))
	if _, _, errno := shadowCall(shadowOpen, ram, uintptr(len(cfg.Memory)), 0, 0, 0); errno != 0 {
		return nil, fmt.Errorf("capybara: open shadow MMU: %w", errno)
	}
	return &vm{ram: cfg.Memory, clock: cfg.ClockNS, features: supportedFeatures(cfg.Features)}, nil
}

type vm struct {
	ram      []byte
	clock    func() uint64
	features uint64
	counter  bool // programs read the CPU's own
	scale    uint64
}

func (v *vm) SupportedFeatures() uint64 { return v.features }

func (v *vm) CanSwitch() bool { return canSwitch(v.features) }

// NativeCounter implements accel.CounterVM. Capybara's clock is the counter
// times a constant.
func (v *vm) NativeCounter() uint64 {
	scale, _, errno := shadowCall(shadowCounter, 0, 0, 0, 0, 0)
	if errno != 0 {
		return 0
	}
	v.counter, v.scale = scale != 0, uint64(scale)
	return uint64(scale)
}

func (v *vm) NewVCPU(id int) (accel.VCPU, error) {
	if id != 0 {
		return nil, fmt.Errorf("capybara: invalid vCPU %d", id)
	}
	c := &vcpu{vm: v}
	c.link.Flushes = uintptr(unsafe.Pointer(&c.flushes))
	return c, nil
}

func (v *vm) Close() error {
	v.ram = nil
	return nil
}

// A flush is the kernel's shadowFlush structure.
type flush struct{ physicalBase, pageTableRoot, start, end uint64 }

type vcpu struct {
	*vm
	// Invalidations wait for the next entry, which applies them before it
	// runs any user code. That saves a system call for each of them.
	flushes [maxFlushes]flush
	link    accel.Link // Pending is the number of entries in use, or flushAll
}

// Native implements accel.NativeVCPU. It takes the CPU's counter for a clock.
func (c *vcpu) Native() (uintptr, *accel.Link) {
	if !c.counter || len(c.ram) == 0 {
		return 0, nil
	}
	c.link.RAM, c.link.Scale = uintptr(unsafe.Pointer(&c.ram[0])), c.scale
	return nativeRun(), &c.link
}

func (c *vcpu) Flush(change accel.Invalidation) error {
	switch {
	case c.link.Pending == flushAll:
	case change.AllSpaces || c.link.Pending == maxFlushes:
		c.link.Pending = flushAll
	default:
		c.flushes[c.link.Pending] = flush{change.Space.PhysicalBase, change.Space.PageTableRoot, change.Start, change.End}
		c.link.Pending++
	}
	return nil
}

func (c *vcpu) Run(entry accel.Entry) (accel.Exit, error) {
	if l := &c.link; l.Exited != 0 {
		l.Exited = 0
		if errno := -l.Event; errno-1 < 4095 {
			return decodeExit(0, 0, syscall.Errno(errno))
		}
		return decodeExit(uintptr(l.Event), uintptr(l.Address), 0)
	}
	// Capybara cannot switch off individual CPU extensions for a task
	// that requested a narrower feature set.
	if entry.Features != c.features {
		return accel.Exit{Reason: accel.InterpretSlice}, nil
	}
	var now uint64
	if !c.counter {
		now = c.clock()
	}
	event, address, errno := shadowCall(shadowRun,
		uintptr(entry.CPUOffset), uintptr(entry.RegistersOffset), uintptr(now),
		uintptr(unsafe.Pointer(&c.flushes)), c.link.Pending)
	runtime.KeepAlive(c)
	c.link.Pending = 0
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
