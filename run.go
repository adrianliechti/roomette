//go:build arm64 || amd64

package roomette

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/kernel"
	"github.com/adrianliechti/roomette/internal/settings"
	"github.com/adrianliechti/roomette/internal/strace"
	"github.com/adrianliechti/roomette/internal/x64"
	"github.com/adrianliechti/roomette/vsock"
)

// The part of WASI that the kernel uses: its command line, its console, a
// source of random numbers and one file, the initramfs, in the directory
// that is open as descriptor 3.
type wasi struct {
	mem     ram
	console io.Writer
	args    []string
	initrd  []byte
	open    map[uint32]int // descriptor to position in the initramfs
	next    uint32
}

// call runs one function with its arguments in s and returns the errno.
// What WASI has of addresses and sizes is 32 bits wide: a kernel with more
// memory than that keeps what it passes below 4 GiB.
func (w *wasi) call(name string, s []uint64) uint32 {
	arg := func(i int) uint32 { return uint32(s[i]) }
	at := func(i int) uint64 { return uint64(arg(i)) }
	switch name {
	case "args_sizes_get":
		size := 0
		for _, a := range w.args {
			size += len(a) + 1
		}
		if !w.mem.WriteUint32Le(at(0), uint32(len(w.args))) || !w.mem.WriteUint32Le(at(1), uint32(size)) {
			return wasiFault
		}
	case "args_get":
		next := arg(1)
		for i, a := range w.args {
			if !w.mem.WriteUint32Le(at(0)+4*uint64(i), next) || !w.mem.Write(uint64(next), append([]byte(a), 0)) {
				return wasiFault
			}
			next += uint32(len(a)) + 1
		}
	case "fd_prestat_get":
		if arg(0) != 3 {
			return wasiBadFile
		}
		// A directory whose name has one byte.
		if !w.mem.Write(at(1), []byte{0, 0, 0, 0, 1, 0, 0, 0}) {
			return wasiFault
		}
	case "path_open":
		path, ok := w.mem.Read(at(2), at(3))
		switch {
		case !ok:
			return wasiFault
		case arg(0) != 3 || string(path) != "initrd":
			return wasiNoEntry
		}
		fd := w.next
		if !w.mem.WriteUint32Le(at(8), fd) {
			return wasiFault
		}
		w.next++
		w.open[fd] = 0
	case "fd_close":
		delete(w.open, arg(0))
	case "fd_filestat_get":
		var stat [64]byte
		if _, ok := w.open[arg(0)]; ok {
			stat[16] = 4 // a regular file
			binary.LittleEndian.PutUint64(stat[32:], uint64(len(w.initrd)))
		} else if arg(0) == 3 {
			stat[16] = 3 // a directory
		} else if arg(0) > 3 {
			return wasiBadFile
		} else {
			stat[16] = 2 // a character device
		}
		if !w.mem.Write(at(1), stat[:]) {
			return wasiFault
		}
	case "fd_read", "fd_write":
		fd := arg(0)
		pos, file := w.open[fd]
		write := name == "fd_write"
		if write && fd != 1 && fd != 2 || !write && fd != 0 && !file {
			return wasiBadFile
		}
		vec, ok := w.mem.records(at(1), at(2), 8)
		result, valid := w.mem.Read(at(3), 4)
		if !ok || !valid {
			return wasiFault
		}
		var total uint32
		for len(vec) > 0 {
			buf, ok := w.mem.Read(uint64(binary.LittleEndian.Uint32(vec)), uint64(binary.LittleEndian.Uint32(vec[4:])))
			vec = vec[8:]
			if !ok {
				if total == 0 {
					return wasiFault
				}
				break
			}
			var done int
			var err error
			switch {
			case write:
				done = len(buf)
				if w.console != nil {
					done, err = w.console.Write(buf)
				}
				if done == 0 && total == 0 && (err != nil || len(buf) != 0) {
					return wasiIO
				}
			case file:
				done = copy(buf, w.initrd[pos:])
				pos += done
				w.open[fd] = pos
			}
			total += uint32(done)
			if done < len(buf) || err != nil {
				break
			}
		}
		binary.LittleEndian.PutUint32(result, total)
	case "random_get":
		buf, ok := w.mem.Read(at(0), at(1))
		if !ok {
			return wasiFault
		}
		rand.Read(buf)
	default:
		return wasiInvalid
	}
	return 0
}

// A vcpu runs one kernel instance and its Linux tasks on one goroutine.
// Each task has its own stack of compiled code.
type vcpu struct {
	id        int
	inst      *kernel.Instance
	user      *userCPU
	fork      int                     // ret_from_fork in the kernel
	parked    map[uint64]*kernel.Task // those that the instance has no seat for
	spare     []*kernel.Task          // stacks available for reuse
	ran       bool
	clock     *x64.Clock // answers the kernel without Go, or nil
	firstUser func()     // shared one-time callback on first entry to user code

	// idle tracks user-mode entries since the last check. It releases
	// translation tables once per idle period.
	entered, seen uint64
	quiet         time.Time
	trimmed       bool
}

// userCode runs after Linux has initialized its devices.
func (v *vcpu) userCode() {
	v.entered++
	if !v.ran {
		v.ran = true
		v.firstUser()
	}
}

// idleAfter is how long a CPU runs no user code before it gives back the
// memory of its translators' tables (idle): as long as Linux waits before
// it reports the pages that it freed (balloon.go).
const idleAfter = 2 * time.Second

// idle runs when Linux sleeps and every idleAfter while asleep. Keep a
// busy CPU's tables warm and release an idle CPU's cached mappings.
func (v *vcpu) idle() {
	if user := v.user; user.group != nil && user.gate.Asked.Load() && user.gate.TryLock() {
		// The compiled kernel can release the gate without checking the
		// inbox. Service any remaining requests before sleeping.
		user.drainRequests()
		user.release()
	}
	entered := v.entered
	if v.user.arm64JIT != nil {
		entered += v.user.arm64JIT.Stats.Native
	}
	if s := v.user.amd64.Translated(); s != nil {
		entered += s.Native
	}
	switch {
	case entered != v.seen:
		v.seen, v.quiet, v.trimmed = entered, time.Now(), false
	case !v.trimmed && time.Since(v.quiet) >= idleAfter:
		v.trimmed = true
		v.user.trim()
	}
}

func (v *vcpu) retire(t *kernel.Task) {
	if len(v.spare) < 16 {
		v.spare = append(v.spare, t)
	} else {
		v.inst.Drop(t)
	}
}

// unpark returns the task that waits by that name on this CPU, or nil.
func (v *vcpu) unpark(name uint64) *kernel.Task {
	if t := v.inst.Unpark(name); t != nil {
		return t
	}
	t := v.parked[name]
	delete(v.parked, name)
	return t
}

// switchTo is the kernel's switch from one Linux task to another on a CPU,
// wasm_switch_to(prev, next, fresh, dead): a switch of stacks. The task
// that comes back from it gets the task that switched to it. Most switches
// do not come here: the compiled kernel does them (kernel.Options.Switch).
func (v *vcpu) switchTo(t *kernel.Task, a []uint64) {
	prev, next := a[0], a[1]
	to := v.unpark(next)
	if uint32(a[2]) != 0 {
		// A task of that name that never ran again has ended.
		if to != nil {
			v.retire(to)
		}
		if n := len(v.spare); n > 0 {
			to, v.spare = v.spare[n-1], v.spare[:n-1]
		} else {
			to = v.inst.NewTask()
		}
		if err := to.Go(v.fork, prev, next); err != nil {
			panic(err)
		}
	} else if to == nil {
		panic(fmt.Sprintf("guest kernel switched to unknown task %#x on CPU %d", next, v.id))
	}
	// The stack that this runs on is free only once the other runs.
	if uint32(a[3]) == 0 {
		if !v.inst.Park(prev, t) {
			v.parked[prev] = t
		}
	} else {
		v.retire(t)
	}
	t.Switch(to, prev)
}

// Run boots the guest and blocks until it powers off or the context is
// cancelled. It returns an *ExitError if the guest ends another way: it
// halts, which is how a guest reports failure, it restarts, or its kernel
// panics.
//
// The kernel is a WebAssembly module. Run compiles it to the host's machine
// code (internal/kernel) and serves what it imports: the devices, the clock
// and the switch between Linux tasks.
func Run(parent context.Context, c Config) (failed error) {
	size := c.Memory
	if size == 0 {
		size = DefaultMemory
	}
	if size < MinMemory || size > MaxMemory || size%(64<<10) != 0 {
		return fmt.Errorf("roomette: memory of %d bytes: it must be a multiple of 64 KiB from %d MiB to %d GiB", size, MinMemory>>20, MaxMemory>>30)
	}
	set, err := settings.Read()
	if err != nil {
		return fmt.Errorf("roomette: %w", err)
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	mod, err := kernel.Decode(c.Kernel)
	if err != nil {
		return fmt.Errorf("roomette: %w", err)
	}
	if limit := mod.MaxMemory(); uint64(size) > limit {
		return fmt.Errorf("roomette: memory of %d MiB: this kernel reaches %d MiB", size>>20, limit>>20)
	}
	// A kernel for several CPUs has a shared memory, and runs on one CPU
	// too.
	smp := len(mod.Mems) == 1 && mod.Mems[0].Shared
	cpus := c.CPUs
	if cpus == 0 {
		cpus = 1
	}
	if cpus < 1 || cpus > MaxCPUs {
		return fmt.Errorf("roomette: %d CPUs: there are 1 to %d", cpus, MaxCPUs)
	}
	if cpus > 1 && !smp {
		return fmt.Errorf("roomette: %d CPUs: this kernel is for one", cpus)
	}
	if !slices.ContainsFunc(mod.Imports, func(i kernel.Import) bool {
		return i.Module == "roomette" && i.Name == "cpu_run" && i.Kind == kernel.KindFunc
	}) {
		return errors.New("kernel is missing the host CPU import")
	}
	initFiles := c.InitFiles
	if len(c.Certificates) > 0 {
		initFiles = maps.Clone(initFiles)
		if initFiles == nil {
			initFiles = map[string][]byte{}
		}
		maps.Copy(initFiles, certificateFiles(c.Certificates))
	}
	initrd, err := Section(c.Kernel, "roomette.initrd")
	if err != nil {
		return err
	}
	disks, err := prepareDisks(c.Disks, cpus)
	if err != nil {
		return err
	}
	// The kernel's console, its boot console before it and a panic's
	// message write to Config.Console one at a time. The console reads
	// Config.ConsoleInput for as long as Run runs.
	cons := &console{out: &consoleOut{w: c.Console}}
	if c.ConsoleInput != nil {
		in := make(chan []byte, consoleBacklog)
		cons.in = in
		go readConsole(ctx, c.ConsoleInput, in, cons.woken)
	}
	// The guest's loopback, shared with the host's: the guest's programs
	// for it (kwbox loopback) and this process talk over the sockets.
	if c.Loopback {
		if c.Network == nil {
			return errors.New("Config.Loopback needs Config.Network")
		}
		if c.Network.lan.access.policy != NetworkDefault {
			return errors.New("Config.Loopback requires NetworkDefault")
		}
		if c.Sockets == nil {
			c.Sockets = vsock.New()
			defer c.Sockets.Close()
		}
		unshare, err := c.Network.shareLoopback(ctx, c.Sockets)
		if err != nil {
			return err
		}
		defer unshare()
	}
	bal := &balloon{}
	devices, err := virtioDevices(c, disks, cons, bal)
	if err != nil {
		return err
	}
	if c.Monitor != nil {
		if err := c.Monitor.attach(bal.memoryStats); err != nil {
			return err
		}
		defer c.Monitor.detach()
	}
	// The guest's memory is at the start of more address space than it
	// has: the kernel's code is compiled without a check on its accesses,
	// and the space is what none of them leaves. One past the memory
	// faults.
	reserved, err := host.Reserve(mod.Reserve(uint64(size)))
	if err != nil {
		return fmt.Errorf("guest memory: %w", err)
	}
	defer host.Release(reserved)
	if err := host.Commit(reserved[:size]); err != nil {
		return fmt.Errorf("guest memory: %w", err)
	}
	host.PreferHuge(reserved[:size])
	mem := ram(reserved[:size])
	m := &machine{mem: mem, disks: disks, boot: time.Now(), finished: make(chan error, 1)}
	vm, err := openVM(ctx, c.Accelerator, set, cpus, m)
	if err != nil {
		return err
	}
	release := host.Reclaim
	if vm != nil {
		defer func() {
			if err := vm.Close(); err != nil {
				failed = errors.Join(failed, fmt.Errorf("roomette: close accelerator: %w", err))
			}
		}()
		// A virtual machine of macOS keeps the pages that it was given:
		// it would not see those that Reclaim puts in their place.
		release = host.Discard
	}
	bal.attach(mem, release)
	defer bal.detach()
	go bal.watch(ctx)
	trace, err := strace.New(set.Strace, mem)
	if err != nil {
		return err
	}
	// A disk's worker and the first CPU look for each other's work for a
	// while before they sleep, where the host has processors to spare. A
	// CPU that waits for another looks for it while the host has one to
	// spare at the time (kernel.Look).
	m.spin = runtime.GOMAXPROCS(0) > cpus+1
	for _, d := range disks {
		d.spin = m.spin
	}
	if c.Network != nil {
		// A pair of queues for each CPU.
		c.Network.link.cpus = cpus
	}
	// The command line is the kernel's own, from its bundle, with what a
	// host that shows the console has no use for left out.
	cmdline := "console=hvc0 rdinit=/init"
	if own, err := Section(c.Kernel, "roomette.cmdline"); err == nil {
		cmdline = string(own)
	}
	cmdline += m.useCounter(vm, cmdline) + " quiet"
	// With a network, the command line has eth0's configuration: the
	// guest's addresses, and the gateway as its route and as its name
	// server. IPv6's is in the form of dracut and systemd's network
	// generator, with the addresses in brackets and the prefix's length for
	// the mask; IPv4's comes last, in the kernel's own form, as the kernel's
	// configuration (CONFIG_IP_PNP) takes the last ip= that it finds. The
	// guest's rc sets them; the kernel passes what it does not know on to
	// /init.
	if c.Network != nil {
		cmdline += " ip=[" + c.Network.IPv6() + "]::[" + GatewayIPv6 + "]:" + strconv.Itoa(netPrefix6) + ":roomette:eth0:off" +
			" ip=" + c.Network.IP() + "::" + GatewayIP + ":" + netMask + ":roomette:eth0:off:" + GatewayIP
	}
	// The guest's rc starts kwbox loopback for it.
	if c.Loopback {
		cmdline += " kw.loopback=1"
	}
	w := &wasi{mem: mem, console: cons.out, args: []string{"vmlinux", cmdline},
		initrd: append(bytes.Clone(initrd), initArchive(initFiles)...), open: map[uint32]int{}, next: 4}

	// The setting stats also says how long the kernel's calls of the
	// host took, by name: the idle loop is poll_oneoff, a device's requests
	// served where they are sent wasm_mmio_write. The lines of
	// the disks time every request, wherever it was served.
	var spent map[string]*hostTime
	var counted sync.Mutex
	if set.Stats != 0 {
		spent = map[string]*hostTime{}
		for _, d := range m.disks {
			d.stats = new([4]hostTime)
		}
		defer reportHostTime(spent, m.disks)
	}
	timed := func(name string, h kernel.HostFunc) kernel.HostFunc {
		if spent == nil || h == nil {
			return h
		}
		counted.Lock()
		defer counted.Unlock()
		total := spent[name]
		if total == nil {
			total = &hostTime{}
			spent[name] = total
		}
		return func(t *kernel.Task, a []uint64) bool {
			start := time.Now()
			defer func() {
				counted.Lock()
				total.calls, total.d = total.calls+1, total.d+time.Since(start)
				counted.Unlock()
			}()
			return h(t, a)
		}
	}
	// An import sees its arguments in order, the 32-bit ones without
	// whatever else their registers held. Those of at most eight are where
	// the kernel has them, in the registers it passes, which the import's
	// result takes the first of: a call of the host allocates nothing.
	adapt := func(ft kernel.FuncType, f func(s []uint64)) kernel.HostFunc {
		for _, t := range append(append([]kernel.ValType{}, ft.Params...), ft.Results...) {
			if t != kernel.I32 && t != kernel.I64 {
				return nil
			}
		}
		return func(t *kernel.Task, a []uint64) bool {
			s := a[:max(len(ft.Params), 1)]
			if len(ft.Params) > 8 {
				s = make([]uint64, len(ft.Params))
				for i := range s {
					if i < 8 {
						s[i] = a[i]
					} else {
						s[i] = t.StackArg(i - 8)
					}
				}
			}
			for i, typ := range ft.Params {
				if typ == kernel.I32 {
					s[i] = uint64(uint32(s[i]))
				}
			}
			f(s)
			if len(ft.Results) == 1 {
				a[0] = s[0]
				if ft.Results[0] == kernel.I32 {
					a[0] = uint64(uint32(s[0]))
				}
			}
			return false
		}
	}
	// Linux runs on all CPUs concurrently. The translators coordinate
	// access to code pages through cpuGroup. Interpreter-only and race
	// builds serialize user execution. The setting x64order=turns serializes
	// just AMD64 tasks. Otherwise x64.Ordering enforces the guest's
	// memory model. Interrupts can wake a CPU waiting for its turn.
	var (
		turn    = make(chan struct{}, 1)
		running sync.WaitGroup // the CPUs after the first
		all     sync.Mutex     // protects the CPU list, console and files
		vcpus   []*vcpu
		ending  bool // no further CPU starts
		group   *cpuGroup
		fork    int
		mt      *mirrorTier
		// Serialize all user code or AMD64 tasks only.
		serial, serialX64 bool
	)
	defer func() {
		for _, v := range vcpus {
			v.user.close()
		}
	}()
	// Enable console input on the first entry to user mode. The compiled
	// kernel no longer needs the compiler's temporary allocations.
	firstUser := sync.OnceFunc(func() {
		cons.begin()
		go debug.FreeOSMemory()
	})
	// Link the compiled kernel directly to translated blocks when possible.
	// Go must see every entry for tracing, profiling and serial execution.
	// Beside an accelerator the links come and go (switcher).
	var linkMu sync.Mutex
	linksDisabled := false // under linkMu: the context is done
	var linkedCPUs []*vcpu // under linkMu
	linkTranslators := func(v *vcpu) {
		if trace != nil || spent != nil || mt != nil || serial {
			return
		}
		user, inst := v.user, v.inst
		if m.tickScale != 0 {
			linkMu.Lock()
			if !linksDisabled {
				v.clock = x64.NewClock(mem, m.tickScale, m.tickOffset)
				code, data := v.clock.Native()
				inst.SetNative("wasi_snapshot_preview1", "clock_time_get", code, data)
			}
			linkMu.Unlock()
		}
		if d := user.direct; d != nil {
			d.setLinks = func(on bool) {
				linkMu.Lock()
				defer linkMu.Unlock()
				var a64Code, a64Data, x64Code, x64Data, clear, clearData uintptr
				if user.arm64JIT != nil && !linksDisabled {
					// It runs none of the guest's code, so it stays while
					// programs run directly.
					clear, clearData = user.arm64JIT.NativeClear()
				}
				if on && !linksDisabled {
					if user.arm64JIT != nil && user.canTranslateARM64 {
						a64Code, a64Data = user.arm64JIT.Native()
					}
					x64Code, x64Data = user.amd64.Native()
				}
				d.runs.Store(false)
				inst.SetNative("roomette", "cpu_run", a64Code, a64Data)
				inst.SetNative("roomette", "cpu_x64_run", x64Code, x64Data)
				inst.SetNative("roomette", "cpu_clear", clear, clearData)
			}
			d.setRun = func() {
				linkMu.Lock()
				defer linkMu.Unlock()
				if !linksDisabled {
					run := "cpu_run"
					if hostIsAMD64 {
						run = "cpu_x64_run"
					}
					d.runs.Store(true)
					inst.SetNative("roomette", run, d.code, uintptr(unsafe.Pointer(d.link)))
				}
			}
			linkMu.Lock()
			linkedCPUs = append(linkedCPUs, v)
			linkMu.Unlock()
			d.setLinks(false)
			return
		}
		user.linkARM64 = func(on bool) {
			linkMu.Lock()
			defer linkMu.Unlock()
			var code, data, clear, cdata uintptr
			if on && !linksDisabled {
				code, data = user.arm64JIT.Native()
			}
			if user.arm64JIT != nil && !linksDisabled {
				clear, cdata = user.arm64JIT.NativeClear()
			}
			inst.SetNative("roomette", "cpu_run", code, data)
			inst.SetNative("roomette", "cpu_clear", clear, cdata)
		}
		if !serialX64 {
			user.linkAMD64 = func() bool {
				linkMu.Lock()
				defer linkMu.Unlock()
				if code, data := user.amd64.Native(); code != 0 && !linksDisabled {
					inst.SetNative("roomette", "cpu_x64_run", code, data)
					return true
				}
				return linksDisabled
			}
		}
		linkMu.Lock()
		linkedCPUs = append(linkedCPUs, v)
		linkMu.Unlock()
		user.linkARM64(user.arm64JIT != nil && user.canTranslateARM64)
	}
	stopLinking := context.AfterFunc(ctx, func() {
		linkMu.Lock()
		linksDisabled = true
		cpus := slices.Clone(linkedCPUs)
		linkMu.Unlock()
		for _, v := range cpus {
			v.inst.SetNative("wasi_snapshot_preview1", "clock_time_get", 0, 0)
			if d := v.user.direct; d != nil {
				d.setLinks(false)
				continue
			}
			v.user.linkARM64(false)
			v.inst.SetNative("roomette", "cpu_x64_run", 0, 0)
		}
	})
	defer stopLinking()
	newCPU := func(id int) (*vcpu, error) {
		user, err := newUserCPU(mem, m.monotonic, group, vm, set)
		if err != nil {
			return nil, fmt.Errorf("guest CPU: %w", err)
		}
		if m.tickScale != 0 {
			user.amd64.UseCounter()
		}
		if cpus > 1 {
			// Atomic operations share memory with Linux and the other CPUs.
			user.arm64.Share()
			user.amd64.Share()
			group.join(user)
		}
		return &vcpu{id: id, user: user, parked: map[uint64]*kernel.Task{}, firstUser: firstUser}, nil
	}
	if cpus > 1 {
		if group, err = newCPUGroup(mem); err != nil {
			return err
		}
		defer group.close()
		serialX64 = x64.TakesTurns()
	}
	// runUser waits for this CPU's turn if user execution is serialized.
	runUser := func(v *vcpu, cpu uint64, x86 bool, run func() uint64) uint64 {
		if ctx.Err() != nil {
			if g := &v.user.gate; g.Held {
				// Let an exclusive operation waiting on this CPU finish.
				g.Held = false
				g.Unlock()
			}
			runtime.Goexit()
		}
		v.userCode()
		if cpus == 1 {
			return run()
		}
		if serial || x86 && serialX64 {
			select {
			case turn <- struct{}{}:
			default:
				word := v.user.irqWord(cpu)
				wake := v.inst.Listen(word)
				if v.user.pending(word) {
					v.inst.Unlisten(word)
					return v.user.interrupted(cpu)
				}
				select {
				case turn <- struct{}{}:
					v.inst.Unlisten(word)
				case <-wake:
					v.inst.Unlisten(word)
					return v.user.interrupted(cpu)
				case <-ctx.Done():
					runtime.Goexit()
				}
			}
			defer func() { <-turn }()
		}
		for {
			if g := &v.user.gate; g.Held {
				// The compiled kernel holds the gate for a pending exit.
				g.Held = false
			} else {
				v.user.enter(cpu)
			}
			event := run()
			v.user.leave()
			// Resume immediately if only the translator requested an exit.
			if !v.user.consumeKick(cpu, event) || ctx.Err() != nil {
				return event
			}
		}
	}
	first, err := newCPU(0)
	if err != nil {
		return err
	}
	vcpus = append(vcpus, first)
	serial = cpus > 1 && (first.user.arm64JIT == nil || raceEnabled)
	if set.Interpret == settings.InterpretMirror {
		if cpus > 1 {
			return errors.New("roomette: ROOMETTE_DEBUG=interpret=mirror is for a guest with one CPU")
		}
		mt = newMirrorTier(mem, m.monotonic)
	}
	var imports func(v *vcpu) func(module, name string, ft kernel.FuncType) kernel.HostFunc
	var importFor func(v *vcpu, module, name string, ft kernel.FuncType) kernel.HostFunc
	// startCPU is wasm_cpu_start(cpu, idle): another instance of the
	// kernel, on a goroutine of its own, that begins with the CPU's idle
	// task.
	startCPU := func(id int, idle uint64) int32 {
		const noMemory, invalid = -12, -22
		all.Lock()
		defer all.Unlock()
		if ending || id <= 0 || id >= cpus || slices.ContainsFunc(vcpus, func(v *vcpu) bool { return v.id == id }) {
			return invalid
		}
		entry, ok := first.inst.Func("kw_secondary_entry")
		if !ok {
			return invalid
		}
		v, err := newCPU(id)
		if err != nil {
			return noMemory
		}
		v.fork = fork
		if v.inst, err = first.inst.Clone(resolver(imports(v), timed)); err != nil {
			v.user.close()
			return noMemory
		}
		v.inst.WhenIdle(idleAfter, v.idle)
		linkTranslators(v)
		task := v.inst.NewTask()
		if err := task.Go(entry, idle); err != nil {
			v.user.close()
			return invalid
		}
		vcpus = append(vcpus, v)
		running.Add(1)
		go func() {
			defer running.Done()
			_, err := v.inst.Run(task)
			if err == nil {
				err = fmt.Errorf("kernel task of CPU %d returned unexpectedly", id)
			}
			select {
			case m.finished <- err:
			case <-ctx.Done():
			}
		}()
		return 0
	}
	// irqWords is where each CPU has its word of interrupts, once it told
	// a device of something.
	var irqWords [MaxCPUs]atomic.Uint64
	acceleratorFailed := func(err error) {
		if ctx.Err() != nil {
			runtime.Goexit()
		}
		select {
		case m.finished <- fmt.Errorf("roomette: accelerator: %w", err):
		case <-ctx.Done():
		}
		runtime.Goexit()
	}
	imports = func(v *vcpu) func(module, name string, ft kernel.FuncType) kernel.HostFunc {
		return func(module, name string, ft kernel.FuncType) kernel.HostFunc {
			return importFor(v, module, name, ft)
		}
	}
	importFor = func(v *vcpu, module, name string, ft kernel.FuncType) kernel.HostFunc {
		user := v.user
		if module != "roomette" && module != "wasi_snapshot_preview1" {
			return nil
		}
		if module == "roomette" && mt != nil && strings.HasPrefix(name, "cpu_") {
			g := mt.cpu
			return adapt(ft, func(s []uint64) {
				mt.call(func() {
					switch name {
					case "cpu_run":
						v.userCode()
						s[0] = uint64(g.Run(s[0], s[1]))
					case "cpu_x64_run":
						v.userCode()
						s[0] = uint64(g.RunX64(s[0], s[1]))
					case "cpu_x64_isa_supported":
						s[0] = g.X64ISA()
					case "cpu_x64_set_isa":
						s[0] = g.SetX64ISA(s[1])
					case "cpu_x64_load_segment":
						s[0] = g.LoadSegment(s[0], uint32(s[1]), uint32(s[2]))
					case "cpu_flush":
						g.Flush(s[1], s[2])
					case "cpu_clear":
						g.Clear()
					case "cpu_set_isa":
						s[0] = g.SetISA(s[1])
					}
				})
			})
		}
		if module == "roomette" {
			switch name {
			case "cpu_run", "cpu_x64_run":
				x86 := name == "cpu_x64_run"
				run := user.runner(x86, acceleratorFailed)
				if trace != nil {
					return adapt(ft, func(s []uint64) {
						cpu, regs := s[0], s[1]
						trace.Resume(regs)
						s[0] = runUser(v, cpu, x86, func() uint64 { return run(cpu, regs) })
						trace.Left(cpu, regs, x86, s[0])
					})
				}
				return adapt(ft, func(s []uint64) {
					s[0] = runUser(v, s[0], x86, func() uint64 { return run(s[0], s[1]) })
				})
			case "cpu_x64_isa_supported":
				return adapt(ft, func(s []uint64) { s[0] = user.amd64Features() })
			case "cpu_x64_set_isa":
				return adapt(ft, func(s []uint64) {
					if user.direct != nil {
						user.direct.disarm()
					}
					user.enter(0)
					s[0] = user.amd64.SetISA(s[1] & user.amd64Features())
					user.leave()
				})
			case "cpu_x64_load_segment":
				return adapt(ft, func(s []uint64) {
					user.enter(0)
					s[0] = user.amd64.LoadSegment(s[0], uint32(s[1]), uint32(s[2]))
					user.leave()
				})
			case "cpu_flush":
				return adapt(ft, func(s []uint64) {
					if err := user.flush(s[0], s[1], s[2]); err != nil {
						acceleratorFailed(fmt.Errorf("flush mappings: %w", err))
					}
				})
			case "cpu_clear":
				return adapt(ft, func(s []uint64) { user.arm64.ClearReservation() })
			case "cpu_set_isa":
				return adapt(ft, func(s []uint64) { s[0] = user.setARM64ISA(s[1]) })
			}
			switch name {
			case "wasm_switch_to":
				return func(t *kernel.Task, a []uint64) bool {
					if ctx.Err() != nil {
						runtime.Goexit()
					}
					v.switchTo(t, a)
					return false
				}
			case "wasm_stack_drop":
				// A task that went on on another CPU left its stack here.
				return adapt(ft, func(s []uint64) {
					if t := v.unpark(s[0]); t != nil {
						v.retire(t)
					}
				})
			case "wasm_cpu_count":
				return adapt(ft, func(s []uint64) { s[0] = uint64(cpus) })
			case "wasm_cpu_start":
				return adapt(ft, func(s []uint64) { s[0] = uint64(uint32(startCPU(int(int32(s[0])), s[1]))) })
			case "wasm_init_flag":
				return adapt(ft, func(s []uint64) { s[0], _ = v.inst.Global("__wasm_init_memory_flag") })
			}
			if !knownDevice(name) {
				return nil
			}
			if name == "wasm_mmio_read" || name == "wasm_mmio_write" {
				// A CPU after the first has its instance, and with it
				// its word of interrupts, only once it runs.
				var word uint64
				own := func() uint64 {
					if word == 0 {
						if word = m.irq; v.id != 0 {
							word, _ = v.inst.Global("kw_irq_word")
						}
						irqWords[v.id].Store(word)
					}
					return word
				}
				f := m.virtio(name, v.id, func() { m.raiseAt(own(), irqVirtio) })
				if name == "wasm_mmio_write" {
					// From the first write of its registers on, a
					// device can wake this CPU by itself.
					return adapt(ft, func(s []uint64) {
						own()
						f(s)
					})
				}
				return adapt(ft, f)
			}
			return adapt(ft, func(s []uint64) { m.device(name, s) })
		}
		switch name {
		case "poll_oneoff":
			return adapt(ft, func(s []uint64) {
				s[0] = uint64(m.poll(ctx, v.inst, cpus > 1, v.idle, s[0], s[1], s[2], s[3]))
			})
		case "sched_yield":
			return adapt(ft, func(s []uint64) {
				if ctx.Err() != nil {
					runtime.Goexit()
				}
				if v.id == 0 {
					m.pollVirtio()
				}
				runtime.Gosched()
				s[0] = 0
			})
		case "proc_exit":
			return adapt(ft, func(s []uint64) {
				var err error
				if code := uint32(s[0]); code != 0 {
					err = &ExitError{Code: int(code)}
				}
				select {
				case m.finished <- err:
				case <-ctx.Done():
				}
				runtime.Goexit()
			})
		case "clock_time_get":
			return adapt(ft, func(s []uint64) {
				if ctx.Err() != nil {
					runtime.Goexit()
				}
				if v.id == 0 {
					m.pollVirtio()
				}
				if v.clock != nil {
					v.clock.Asked(m.monotonic())
				}
				var ns int64
				switch uint32(s[0]) {
				case 0:
					ns = wallClock()
				case 1, 2, 3:
					ns = int64(m.monotonic())
				default:
					s[0] = wasiInvalid
					return
				}
				s[0] = 0
				if !mem.WriteUint64Le(s[2], uint64(ns)) {
					s[0] = wasiFault
				}
			})
		}
		if !smp {
			return adapt(ft, func(s []uint64) { s[0] = uint64(w.call(name, s)) })
		}
		return adapt(ft, func(s []uint64) {
			all.Lock()
			defer all.Unlock()
			s[0] = uint64(w.call(name, s))
		})
	}

	// The virtio devices are there before the kernel's imports resolve.
	// What wakes the first CPU for them needs its instance, which follows.
	var interrupt func(cpu int)
	if cpus > 1 {
		interrupt = func(cpu int) {
			// The CPU that the device last heard from, or the first.
			word := irqWords[cpu].Load()
			if word == 0 {
				word = m.irq
			}
			m.raiseAt(word, irqVirtio)
			first.inst.Notify(word, ^uint32(0))
		}
	} else if vm != nil {
		// The CPU looks once it is back in the kernel, and does not come
		// back for a while where it runs user code itself.
		interrupt = func(int) {
			m.bell.Ring()
			first.user.direct.interrupt()
		}
	}
	m.startVirtio(devices, interrupt)

	// The kernel computes CRC32C from tables; the host's processor has
	// instructions for it (crc.go). A kernel whose crc32c is not the
	// function this expects computes its own.
	hooks := map[string]kernel.HookFunc{}
	if e, ok := mod.Exports[crcExport]; ok && e.Kind == kernel.KindFunc && int(e.Index) >= mod.ImportedFuncs && crcType(mod.Types[mod.Funcs[e.Index]]) {
		hooks[crcExport] = kernel.HookFunc{CanReturn: true, Arg: 2, AtLeast: crcHostBytes, Func: func(_ *kernel.Task, a []uint64) bool {
			if a[2] < crcHostBytes {
				return false
			}
			data, ok := mem.Read(a[1], a[2])
			if !ok {
				return false
			}
			a[0] = uint64(crc32c(uint32(a[0]), data))
			return true
		}}
	}

	// With one CPU the kernel's atomic accesses are plain ones: nothing
	// comes between the parts of one, as long as the host changes the
	// kernel's memory only from the kernel's own goroutine.
	inst, err := kernel.Instantiate(mod, kernel.Options{Memory: mem, Import: resolver(imports(first), timed), Hooks: hooks, Switch: "wasm_switch_to",
		Alone: cpus == 1, Detached: cpus > 1, Done: ctx.Done()})
	if err != nil {
		return fmt.Errorf("compile guest kernel: %w", err)
	}
	defer inst.Close()
	first.inst = inst
	inst.WhenIdle(idleAfter, first.idle)
	linkTranslators(first)
	start, ok1 := inst.Func("_start")
	fork, ok2 := inst.Func("ret_from_fork")
	irq, ok3 := inst.Global("wasm_host_irqs")
	if !ok1 || !ok2 || !ok3 {
		return errors.New("kernel is missing its scheduler exports")
	}
	// Validate the register and event layouts before Linux starts.
	version, ok := inst.Func("kw_abi_version")
	if !ok {
		return errors.New("kernel does not export kw_abi_version")
	}
	if v, err := inst.NewTask().Call(version); err != nil || v != accel.ABIVersion {
		return fmt.Errorf("unsupported guest CPU ABI %d (%v)", uint32(v), err)
	}
	m.irq, first.fork = irq, fork
	// The devices stop once no CPU runs: Run's last step before it returns.
	defer m.vio.Close()
	// A goroutine of the host interrupts the first CPU by its word of
	// interrupts where the kernel's atomic accesses are the host's, and else
	// has the CPU raise the interrupts itself.
	if cpus > 1 {
		m.interruptFirst = func(bits uint32) {
			m.raiseAt(m.irq, bits)
			inst.Notify(m.irq, ^uint32(0))
		}
	} else {
		m.interruptFirst = func(bits uint32) {
			m.held.Or(bits)
			m.bell.Ring()
			if d := first.user.direct; d != nil {
				d.interrupt()
			}
		}
		// The idle loop of the one CPU sleeps at the bell (poll).
		stop := context.AfterFunc(ctx, m.bell.Ring)
		defer stop()
	}
	if earlyIRQs != 0 {
		m.interruptFirst(earlyIRQs)
	}
	task := inst.NewTask()
	if err := task.Go(start); err != nil {
		return err
	}
	// The host keeps the kernel's wall clock with its own until the guest
	// ends, and touches the guest's memory no longer after.
	clocked := make(chan struct{})
	go func() {
		defer close(clocked)
		m.watchClock(ctx)
	}()
	// A kernel import ends this goroutine on poweroff or cancellation.
	// A vCPU opens and closes on the same OS thread, even on Goexit.
	stopped := make(chan struct{})
	var acceleratorCloseErr error
	go func() {
		defer close(stopped)
		if d := first.user.direct; d != nil {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			release, err := d.open(ctx, first.id)
			if err != nil {
				acceleratorFailed(err)
			}
			defer func() { acceleratorCloseErr = release() }()
		}
		_, err := inst.Run(task)
		if err == nil {
			err = errors.New("kernel task returned unexpectedly")
		}
		select {
		case m.finished <- err:
		case <-ctx.Done():
		}
	}()
	select {
	case err = <-m.finished:
	case <-parent.Done():
		err = parent.Err()
	}
	cancel()
	<-clocked
	// Wake sleeping CPUs and interrupt any task spinning on another CPU.
	all.Lock()
	ending = true
	for _, v := range vcpus {
		if word, ok := v.inst.Global("kw_irq_word"); ok && cpus > 1 {
			m.raiseAt(word, ipiStop)
			v.inst.Notify(word, ^uint32(0))
		}
	}
	all.Unlock()
	<-stopped
	running.Wait()
	if acceleratorCloseErr != nil {
		return errors.Join(err, fmt.Errorf("roomette: close accelerator: %w", acceleratorCloseErr))
	}
	return err
}

// resolver is what answers for the imports of one CPU's instance.
func resolver(imports func(module, name string, ft kernel.FuncType) kernel.HostFunc, timed func(string, kernel.HostFunc) kernel.HostFunc) func(module, name string, ft kernel.FuncType) kernel.HostFunc {
	return func(module, name string, ft kernel.FuncType) kernel.HostFunc {
		return timed(name, imports(module, name, ft))
	}
}

func reportHostTime(spent map[string]*hostTime, disks []*disk) {
	for i, disk := range disks {
		d := disk.stats
		fmt.Fprintf(os.Stderr, "native: disk %d: %.3f s in %d reads of %d KiB, %.3f s in %d writes of %d KiB, %.3f s in %d flushes, %.3f s in %d discards and write-zeroes of %d MiB\n", i,
			d[0].d.Seconds(), d[0].calls, d[0].bytes>>10, d[1].d.Seconds(), d[1].calls, d[1].bytes>>10, d[2].d.Seconds(), d[2].calls, d[3].d.Seconds(), d[3].calls, d[3].bytes>>20)
	}
	var names []string
	for name, t := range spent {
		if t.calls > 0 {
			names = append(names, name)
		}
	}
	sort.Slice(names, func(i, j int) bool { return spent[names[i]].d > spent[names[j]].d })
	for _, name := range names[:min(len(names), 6)] {
		fmt.Fprintf(os.Stderr, "native: %.3f s in %d calls of %s\n", spent[name].d.Seconds(), spent[name].calls, name)
	}
}
