//go:build linux && (amd64 || arm64)

// Package kvm runs Linux user code on the CPU with the host's KVM. The
// WebAssembly kernel stays in Roomette. The VM holds a small monitor in the
// CPU's privileged mode, which loads and saves registers, answers reads of
// the clock and leaves the VM for everything else.
//
// The CPU translates user addresses with tables of this package. It sees
// the pages that Linux allows and the monitor, which user code cannot
// reach. Linux's own memory is not mapped at any address of the VM.
package kvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
	"golang.org/x/sys/unix"
)

// The VM's physical memory: the monitor with the page tables, and Linux's
// memory above 4 GiB, where x86 has no devices. An offset below 2 MiB gives
// both the alignment of the host's huge pages.
const (
	monitorBase = 256 << 20
	ramBase     = 4 << 30
	hugePage    = 2 << 20
)

// The monitor's pages, in physical memory and at monitorVA.
const (
	codePage = iota
	statePage
	systemPage // descriptor tables on AMD64
	stackPage
	mappedPages // the pages after these are not mapped
	rootPage
	upperPage
	middlePage
	leafPage
	tablePages // the user's page tables, up to the end
)

// The monitor has the last 2 MiB of the address space.
const monitorVA = 0xffffffffffe00000

// codeSize is the size of the monitor's code, with its padding.
const codeSize = pageSize

// Open implements accel.Backend for one CPU of the host's architecture.
func Open(ctx context.Context, cfg accel.Config) (accel.VM, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Arch != runtime.GOARCH || cfg.ABIVersion != frameVersion || cfg.CPUs != 1 {
		return nil, fmt.Errorf("kvm: %s, ABI %d, %d CPUs: %w", cfg.Arch, cfg.ABIVersion, cfg.CPUs, accel.ErrUnavailable)
	}
	features := supportedFeatures(cfg.Features)
	if err := checkHost(features); err != nil {
		return nil, fmt.Errorf("kvm: %w: %w", accel.ErrUnavailable, err)
	}
	if size := len(cfg.Memory); size == 0 || size%os.Getpagesize() != 0 || address(cfg.Memory)%uintptr(os.Getpagesize()) != 0 {
		return nil, errors.New("kvm: need page-aligned memory")
	}
	system, err := unix.Open("/dev/kvm", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("kvm: %w: open /dev/kvm: %w", accel.ErrUnavailable, err)
	}
	v := &vm{system: system, fd: -1, ram: cfg.Memory, clock: cfg.ClockNS, features: features}
	if err := v.open(); err != nil {
		return nil, errors.Join(fmt.Errorf("kvm: %w", err), v.Close())
	}
	return v, nil
}

// The register frames of version 7 of the Roomette kernel ABI.
const frameVersion = 7

type vm struct {
	system, fd int
	ram        []byte
	ramAddr    uint64 // where the VM has ram
	memory     []byte // the monitor and the page tables, at monitorBase
	tables     *tables
	clock      func() uint64
	features   uint64
}

func (v *vm) open() error {
	version, err := ioctl(v.system, kvmGetAPIVersion, 0)
	if err != nil || version != 12 {
		return fmt.Errorf("%w: KVM API version %d (%v)", accel.ErrUnavailable, version, err)
	}
	for _, extension := range []struct {
		number uintptr
		name   string
	}{
		{3, "user memory"}, {16, "changes of the host's mappings"}, {136, "immediate exits"},
	} {
		if n, err := ioctl(v.system, kvmCheckExtension, extension.number); err != nil || n == 0 {
			return fmt.Errorf("%w: this KVM lacks %s", accel.ErrUnavailable, extension.name)
		}
	}
	v.ramAddr = ramBase + uint64(address(v.ram))%hugePage
	kind, err := v.machineType(v.ramAddr + uint64(len(v.ram)))
	if err != nil {
		return err
	}
	fd, err := ioctl(v.system, kvmCreateVM, kind)
	if err != nil {
		return fmt.Errorf("create a VM: %w", err)
	}
	v.fd = int(fd)

	// Tables that map all of the memory take a 512th of it. Leave as much
	// again for the parts of address spaces that are sparse.
	size := (16<<20 + len(v.ram)/256 + hugePage - 1) &^ (hugePage - 1)
	v.memory, err = unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON|unix.MAP_NORESERVE)
	if err != nil {
		return fmt.Errorf("allocate page tables: %w", err)
	}
	for slot, region := range []memoryRegion{
		{address: v.ramAddr, size: uint64(len(v.ram)), host: address(v.ram)},
		{address: monitorBase, size: uint64(size), host: address(v.memory)},
	} {
		region.slot = uint32(slot)
		if _, err := ioctl(v.fd, kvmSetUserMemoryRegion, uintptr(unsafe.Pointer(&region))); err != nil {
			return fmt.Errorf("give the VM its memory: %w", err)
		}
	}
	v.mapMonitor()
	first := tablePages * pageSize
	v.tables = newTables(v.ram, v.ramAddr, v.memory[first:], monitorBase+uint64(first), monitorEntry)
	return v.setup()
}

// page is one of the monitor's pages.
func (v *vm) page(n int) []byte { return v.memory[n*pageSize:][:pageSize] }

func (v *vm) table(n int) *table { return (*table)(unsafe.Pointer(&v.page(n)[0])) }

// mapMonitor copies the monitor's code to the VM and maps the pages that it
// uses, for the privileged mode alone.
func (v *vm) mapMonitor() {
	code := v.page(codePage)
	copy(code, unsafe.Slice((*byte)(monitorCode()), codeSize))
	cleanCode(code)
	next := func(page int) uint64 { return monitorBase + uint64(page)*pageSize }
	v.table(rootPage)[511] = tableEntry(next(upperPage))
	v.table(upperPage)[511] = tableEntry(next(middlePage))
	v.table(middlePage)[511] = tableEntry(next(leafPage))
	for i := range mappedPages {
		v.table(leafPage)[i] = monitorPageEntry(next(i), i)
	}
}

func (v *vm) SupportedFeatures() uint64 { return v.features }

func (v *vm) Close() error {
	var err error
	if v.fd >= 0 {
		err = unix.Close(v.fd)
	}
	if v.memory != nil {
		err = errors.Join(err, unix.Munmap(v.memory))
	}
	err = errors.Join(err, unix.Close(v.system))
	v.system, v.fd, v.ram, v.memory, v.tables = -1, -1, nil, nil, nil
	return err
}

func (v *vm) NewVCPU(id int) (accel.VCPU, error) {
	if id != 0 {
		return nil, fmt.Errorf("kvm: invalid vCPU %d", id)
	}
	c := &vcpu{vm: v, fd: -1, thread: unix.Gettid(), process: unix.Getpid(), slot: -1}
	if err := c.open(); err != nil {
		return nil, errors.Join(fmt.Errorf("kvm: %w", err), c.Close())
	}
	return c, nil
}

func (c *vcpu) open() error {
	fd, err := ioctl(c.vm.fd, kvmCreateVCPU, 0)
	if err != nil {
		return fmt.Errorf("create a vCPU: %w", err)
	}
	c.fd = int(fd)
	size, err := ioctl(c.system, kvmGetVCPUMmapSize, 0)
	if err != nil {
		return fmt.Errorf("size of the vCPU's shared memory: %w", err)
	}
	if c.shared, err = unix.Mmap(c.fd, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED); err != nil {
		return fmt.Errorf("map the vCPU's shared memory: %w", err)
	}
	c.run = (*runState)(unsafe.Pointer(&c.shared[0]))
	c.state = (*monitorState)(unsafe.Pointer(&c.page(statePage)[0]))
	if err := c.setup(); err != nil {
		return err
	}
	c.watcher.start(&c.runs, func() bool { return atomic.LoadUint64(&c.state.start) != 0 }, c.Interrupt)
	return nil
}

// A vcpu is a CPU of the VM. All but Interrupt runs on its thread.
type vcpu struct {
	*vm
	fd              int
	process, thread int
	shared          []byte // of KVM, with run at its start
	run             *runState
	state           *monitorState
	slot            int  // the address space that the CPU has, or -1
	newCode         bool // instruction fetches must see memory again
	arch            archState

	// runs counts the entries and exits of Run: odd is inside.
	runs    atomic.Uint64
	watcher watcher
}

// runState is the start of struct kvm_run.
type runState struct {
	// The first byte asks for an exit once the CPU can take an interrupt.
	// The second makes KVM_RUN return at once.
	request       uint32
	_             uint32
	exitReason    uint32
	readyForIRQ   uint8
	interruptFlag uint8
	flags         uint16
	_             [2]uint64
	exit          [4]uint64 // by exitReason
}

const (
	requestWindow = 1 << 0
	requestExit   = 1 << 8
)

// Interrupt ends the current Run, from any thread. One that is about to
// start ends with its slice at the latest, as the watcher sees to. The
// signal is the one that Go itself interrupts threads with, whose handler
// does nothing for code outside Go.
func (c *vcpu) Interrupt() {
	if c.runs.Load()&1 != 0 {
		atomic.OrUint32(&c.run.request, requestExit)
		unix.Tgkill(c.process, c.thread, unix.SIGURG)
	}
}

func (c *vcpu) Flush(change accel.Invalidation) error {
	c.tables.flush(change)
	return nil
}

func (c *vcpu) Close() error {
	c.watcher.close()
	var err error
	if c.shared != nil {
		err = unix.Munmap(c.shared)
	}
	if c.fd >= 0 {
		err = errors.Join(err, unix.Close(c.fd))
	}
	c.shared, c.run, c.state, c.fd = nil, nil, nil, -1
	return err
}

func (c *vcpu) Run(entry accel.Entry) (accel.Exit, error) {
	// The CPU cannot switch off individual extensions for a guest that
	// asked for fewer than it was offered.
	frame := c.ram[entry.RegistersOffset:][:frameSize]
	if entry.Features != c.features || !c.load(frame) {
		return accel.Exit{Reason: accel.InterpretSlice}, nil
	}
	slot := c.tables.enter(entry.Space)
	space := &c.tables.spaces[slot]
	if space.retry {
		space.retry = false
		code, _ := c.tables.fault(slot, space.fault, space.access)
		c.clean(code)
	}
	c.watcher.wake()
	c.runs.Add(1)
	defer c.runs.Add(1)
	for {
		// A fault that Linux need not see leaves the registers where they
		// are, in the monitor's page.
		c.prepare(slot)
		if err := c.enter(); err != nil {
			return accel.Exit{}, fmt.Errorf("kvm: %w", err)
		}
		exit := c.decode()
		if exit.Reason == accel.PageFault {
			if code, ok := c.tables.fault(slot, exit.Address, exit.Access); ok {
				c.clean(code)
				c.resume()
				continue
			}
			space.fault, space.access, space.retry = exit.Address, exit.Access, true
		}
		c.save(frame)
		return exit, nil
	}
}

func (c *vcpu) clean(code [][]byte) {
	for _, page := range code {
		cleanCode(page)
		c.newCode = true
	}
}

// enter runs the VM until the monitor leaves it. A signal ends user code
// with an interrupt of the VM, so that the monitor saves its registers.
func (c *vcpu) enter() error {
	var interrupt interruption
	atomic.StoreUint64(&c.state.start, 0)
	for {
		// KVM reads the last exit's reason here, to complete a doorbell.
		_, _, errno := syscall.RawSyscall(syscall.SYS_IOCTL, uintptr(c.fd), kvmRun, 0)
		switch {
		case errno == syscall.EINTR || errno == syscall.EAGAIN:
			atomic.AndUint32(&c.run.request, ^uint32(requestExit))
			if err := interrupt.raise(c); err != nil {
				return err
			}
		case errno != 0:
			return fmt.Errorf("run: %w", errno)
		case c.run.exitReason == exitWindow:
			if err := interrupt.raise(c); err != nil {
				return err
			}
		case c.left():
			return interrupt.lower(c)
		default:
			return fmt.Errorf("unexpected exit %d, %#x", c.run.exitReason, c.run.exit)
		}
	}
}

// scaleOf is the factor, in units of 2⁻³², that turns ticks of a counter
// into nanoseconds. It is slightly low. Within a slice the guest's clock so
// never passes the host's, which Linux reads and which may be adjusted by
// up to 500 ppm. The next slice starts from the host's again.
func scaleOf(hertz uint64) uint64 {
	const slow = 600 // ppm
	return uint64(float64(1<<32) * 1e9 / float64(hertz) * (1 - slow/1e6))
}

// A watcher ends each Run that lasts longer than one or two slices, for
// Linux's timers. It sleeps while the CPU is idle.
type watcher struct {
	runs   *atomic.Uint64
	asleep atomic.Bool
	alarm  chan struct{}
	stop   chan struct{}
	done   chan struct{}
}

const (
	slice = time.Millisecond
	// The watcher sleeps after so many slices without a Run.
	idleSlices = 20
)

// start watches runs. A slice starts once entered says that the monitor
// runs. Entries can take longer than a slice on a slow host, where user code
// would otherwise never get to its first instruction.
func (w *watcher) start(runs *atomic.Uint64, entered func() bool, interrupt func()) {
	w.runs = runs
	w.alarm, w.stop, w.done = make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(w.done)
		var last uint64
		running := false
		for idle := 0; ; {
			select {
			case <-w.stop:
				return
			case <-time.After(slice):
			}
			now := w.runs.Load()
			switch {
			case now == last && now&1 == 0:
				idle++
			case now == last && running:
				interrupt()
			default:
				idle, running = 0, now&1 != 0 && entered()
			}
			last = now
			if idle < idleSlices {
				continue
			}
			w.asleep.Store(true)
			if w.runs.Load() == last {
				select {
				case <-w.stop:
					return
				case <-w.alarm:
				}
			}
			w.asleep.Store(false)
			idle = 0
		}
	}()
}

func (w *watcher) wake() {
	if w.asleep.Load() {
		select {
		case w.alarm <- struct{}{}:
		default:
		}
	}
}

func (w *watcher) close() {
	if w.stop != nil {
		close(w.stop)
		<-w.done
		w.stop = nil
	}
}
