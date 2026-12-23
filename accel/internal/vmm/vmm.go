//go:build (linux && (amd64 || arm64)) || (darwin && arm64)

// Package vmm runs Linux user code on the CPU in a virtual machine of the
// host's hypervisor: KVM on Linux, Hypervisor.framework on macOS. The
// WebAssembly kernel stays in Roomette. The VM holds a small monitor in the
// CPU's privileged mode, which loads and saves registers, answers reads of
// the clock and leaves the VM for everything else.
//
// The CPU translates user addresses with tables of this package. It sees
// the pages that Linux allows and the monitor, which user code cannot
// reach. Linux's own memory is not mapped at any address of the VM.
//
// Packages accel/kvm and accel/hvf offer it to callers. A host's files have
// what is particular to its hypervisor: hostVM, hostVCPU, and their methods
// open, close, enter and kick.
package vmm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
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
		return nil, fmt.Errorf("%s: %s, ABI %d, %d CPUs: %w", hypervisor, cfg.Arch, cfg.ABIVersion, cfg.CPUs, accel.ErrUnavailable)
	}
	features := supportedFeatures(cfg.Features)
	if err := checkHost(); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", hypervisor, accel.ErrUnavailable, err)
	}
	if !canSwitch(features) {
		// System calls are too slow here for programs that only run directly.
		return nil, fmt.Errorf("%s: %w: the translators need features that the CPU lacks", hypervisor, accel.ErrUnavailable)
	}
	if size := len(cfg.Memory); size == 0 || size%os.Getpagesize() != 0 || address(cfg.Memory)%uintptr(os.Getpagesize()) != 0 {
		return nil, fmt.Errorf("%s: need page-aligned memory", hypervisor)
	}
	v := &vm{ram: cfg.Memory, clock: cfg.ClockNS, features: features}
	v.ramAddr = ramBase + uint64(address(v.ram))%hugePage
	if err := v.open(); err != nil {
		return nil, errors.Join(fmt.Errorf("%s: %w", hypervisor, err), v.Close())
	}
	return v, nil
}

// The register frames of version 7 of the Roomette kernel ABI.
const frameVersion = 7

type vm struct {
	hostVM
	ram      []byte
	ramAddr  uint64 // where the VM has ram
	memory   []byte // the monitor and the page tables, at monitorBase
	tables   *tables
	clock    func() uint64
	features uint64
}

// allocate makes the memory for the monitor and the page tables. The host
// then gives it to the VM, and calls fill.
func (v *vm) allocate() (err error) {
	// Tables that map all of the memory take a 512th of it. Leave as much
	// again for the parts of address spaces that are sparse.
	size := (16<<20 + len(v.ram)/256 + hugePage - 1) &^ (hugePage - 1)
	v.memory, err = unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON|unix.MAP_NORESERVE)
	if err != nil {
		return fmt.Errorf("allocate page tables: %w", err)
	}
	return nil
}

func (v *vm) fill() {
	v.mapMonitor()
	first := tablePages * pageSize
	v.tables = newTables(v.ram, v.ramAddr, v.memory[first:], monitorBase+uint64(first), monitorEntry)
}

func address(b []byte) uintptr { return uintptr(unsafe.Pointer(&b[0])) }

// monitorCode is where the monitor is in the program. Its code does not
// depend on its own address.
func monitorCode() unsafe.Pointer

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

func (v *vm) CanSwitch() bool { return true } // or Open fails

func (v *vm) Close() error {
	err := v.close()
	if v.memory != nil {
		err = errors.Join(err, unix.Munmap(v.memory))
	}
	v.ram, v.memory, v.tables = nil, nil, nil
	return err
}

func (v *vm) NewVCPU(id int) (accel.VCPU, error) {
	if id != 0 {
		return nil, fmt.Errorf("%s: invalid vCPU %d", hypervisor, id)
	}
	c := &vcpu{vm: v, slot: -1}
	c.state = (*monitorState)(unsafe.Pointer(&c.page(statePage)[0]))
	if err := c.open(); err != nil {
		return nil, errors.Join(fmt.Errorf("%s: %w", hypervisor, err), c.Close())
	}
	c.watcher.start(&c.runs, func() bool { return atomic.LoadUint64(&c.state.start) != 0 }, c.Interrupt)
	return c, nil
}

// A vcpu is a CPU of the VM. All but Interrupt runs on its thread.
type vcpu struct {
	*vm
	hostVCPU
	state   *monitorState
	slot    int  // the address space that the CPU has, or -1
	newCode bool // instruction fetches must see memory again
	arch    archState

	// runs counts the entries and exits of Run: odd is inside.
	runs    atomic.Uint64
	watcher watcher
}

// Interrupt ends the current Run, from any thread. One that is about to
// start ends with its slice at the latest, as the watcher sees to.
func (c *vcpu) Interrupt() {
	if c.runs.Load()&1 != 0 {
		c.kick()
	}
}

func (c *vcpu) Close() error {
	c.watcher.close()
	return c.hostVCPU.close()
}

func (c *vcpu) Flush(change accel.Invalidation) error {
	c.tables.flush(change)
	return nil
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
	for handled := 0; ; handled++ {
		// A fault that Linux need not see leaves the registers where they
		// are, in the monitor's page.
		c.prepare(slot)
		if err := c.enter(); err != nil {
			return accel.Exit{}, fmt.Errorf("%s: %w", hypervisor, err)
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
		exit.Handled = handled
		return exit, nil
	}
}

func (c *vcpu) clean(code [][]byte) {
	for _, page := range code {
		cleanCode(page)
		c.newCode = true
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
