// Package roomette runs a Linux guest inside a Go process.
package roomette

import (
	"crypto/x509"
	_ "embed"
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/kernel"
	"github.com/adrianliechti/roomette/internal/virtio"
	"github.com/adrianliechti/roomette/internal/x64"
	"github.com/adrianliechti/roomette/vsock"
)

// Bundle is the kernel for Run, which compiles it to the host's machine
// code: its memory has 64-bit addresses, and it is built for several CPUs
// (Config.CPUs).
//
//go:embed bundle/roomette.wasm
var Bundle []byte

// Bundle32 is the same kernel for one CPU and with 32-bit addresses, and
// so with at most Max32Memory of memory. It is for a host that hands the
// kernel to a WebAssembly engine (examples/browser): an engine checks
// every access to a memory of 64-bit addresses. Run boots it too.
//
//go:embed bundle/roomette32.wasm
var Bundle32 []byte

// A Config is a guest for Run: its kernel, and what it has of devices,
// memory and CPUs. Only Kernel is needed.
type Config struct {
	// Kernel is the kernel to boot: Bundle, Bundle32 or another build
	// of it (KernelBytes).
	Kernel []byte
	// InitFiles are files for the kernel's initramfs, each executable, by
	// their paths in it. A name that ends in a slash is a directory. One
	// named init is the guest's first program in place of the kernel's
	// own; those below kw/layer/ are laid over a distribution's root.
	InitFiles map[string][]byte
	// Disks are the guest's block devices: /dev/vda, /dev/vdb and so on.
	Disks []Disk
	// Console receives the guest's console, hvc0: the kernel's messages
	// and what the guest's programs write to it.
	Console io.Writer
	// ConsoleInput, if set, is what the guest's programs read from the
	// console, as if typed at a terminal. Run reads from it until it ends
	// or Run returns; a read that is under way then is lost, and Run does
	// not wait for it. Console is not read from, even where it could be.
	ConsoleInput io.Reader
	// Network, from NewNetwork, NewNetworkWithPolicy or Network.Join,
	// is the guest's eth0. Without it the guest has no network.
	Network *Network
	// Certificates are certificate authorities for the guest to trust
	// besides its distribution's, such as HostCertificates(). Before the
	// distribution's init starts, the boot layer's rc adds those that the
	// bundle of its image lacks to its trust store, with
	// update-ca-certificates or update-ca-trust, or else at the end of its
	// bundle of certificates. It does where they changed
	// since the last boot of a distribution whose changes the data disk
	// keeps, and takes them out again when there are none.
	Certificates []*x509.Certificate
	// Loopback shares the host's loopback with the guest's, for TCP and
	// UDP: on either side, a port of 127.0.0.1 and ::1 is the program of
	// that side that takes it, and where there is none the other side's.
	// A program of the guest reaches what listens on the host's loopback
	// as its own localhost, from the moment that listens, and a program of
	// the host reaches what the guest listens on, within a second or so of
	// that, also where it listens on the guest's loopback alone. Either
	// program has a peer on its own loopback. A port that both sides have
	// is each side's own, and one that the host does not let this process
	// open, as those below 1024 on some systems, stays the guest's.
	//
	// It takes a Network with NetworkDefault access and this version's
	// boot layer (kwbox loopback). The guest's kernel runs its programs
	// for sockets in the guest's network namespace. A container in that
	// namespace shares the host's loopback with the guest, and one with
	// a network of its own keeps a loopback of its own.
	Loopback bool
	// Sockets is the guest's AF_VSOCK device: streams between programs of
	// the guest and the host, with no network between them (vsock.New).
	// Without it the guest has no such sockets, but for Loopback's own.
	// The ports from 0x6b770000 to 0x6b77ffff, the host's and the guest's,
	// are Roomette's.
	Sockets *vsock.Device
	// Shares are the file systems of the host that the guest mounts, each
	// by its tag: mount -t virtiofs TAG DIRECTORY.
	Shares []Share
	// Monitor, if set, reads how the guest's kernel uses its memory while
	// the guest runs (Monitor.MemoryStats).
	Monitor *Monitor
	// Memory is the guest's memory in bytes: a multiple of 64 KiB, from
	// MinMemory to MaxMemory. 0 means DefaultMemory. Only the pages the
	// guest touches take the host's memory.
	Memory int64
	// CPUs is how many CPUs the guest has, from 1 to MaxCPUs. 0 means 1.
	// More than one take a kernel that is built for several, as Bundle
	// is. Each CPU is a thread of the host, and the kernel and the guest's
	// programs run on all of them at once. The programs take turns
	// instead where the host has no translator for them. Those for x86-64
	// keep x86-64's order of memory accesses on an ARM64 host, whose
	// processors keep less of it, with ordered accesses and barriers
	// (ROOMETTE_DEBUG=x64order).
	CPUs int
	// Accelerator is what runs programs for the host's architecture
	// directly on its CPU, where that is faster. Those for the other
	// architecture, and all with accel.None, use Roomette's translators.
	//
	// nil is automatic: a backend that the host has (auto.Open) for a
	// guest that it can run, with one CPU and up to 4 GiB of memory, and
	// else the translators. With a backend that is named here, such as
	// auto.Open, Run fails instead where it cannot start. The user of the
	// program has the last word, with ROOMETTE_ACCEL.
	//
	// With a backend the guest sees fewer CPU features than with the
	// translators alone: those of the host's CPU, and no SVE, pointer
	// authentication or AVX-512.
	Accelerator accel.Backend
}

// An ExitError is Run's error for a guest that ended, but not by powering
// off. Code says how: ExitHalt, ExitRestart or ExitPanic.
type ExitError struct {
	Code int
}

// The codes of an ExitError.
const (
	ExitHalt    = 1   // the guest halted, which is how one reports failure
	ExitRestart = 2   // the guest restarted
	ExitPanic   = 253 // the guest's kernel panicked: the console says why
)

func (e *ExitError) Error() string {
	switch e.Code {
	case ExitHalt:
		return "roomette: the guest halted"
	case ExitRestart:
		return "roomette: the guest restarted"
	case ExitPanic:
		return "roomette: the guest's kernel panicked"
	}
	return fmt.Sprintf("roomette: the guest exited with code %d", e.Code)
}

// MaxCPUs is the most CPUs a guest may have: what the kernel is built for
// (CONFIG_NR_CPUS).
const MaxCPUs = 16

// The guest's memory: what Config.Memory may be, and what it is if 0.
// MaxMemory is what the kernel is linked to reach; with 32-bit addresses
// (Bundle32) it reaches Max32Memory.
const (
	MinMemory     = 64 << 20
	MaxMemory     = 128 << 30
	Max32Memory   = 4 << 30
	DefaultMemory = 3 << 30
)

const (
	wasiBadFile = 8
	wasiFault   = 21
	wasiInvalid = 28
	wasiIO      = 29
	wasiNoEntry = 44
)

// ram is the guest's memory. A read or write outside it reports false.
// Addresses and sizes are the kernel's: 64 bits wide, whatever they hold.
type ram []byte

func (r ram) in(offset, n uint64) bool { return n <= uint64(len(r)) && offset <= uint64(len(r))-n }

func (r ram) Read(offset, n uint64) ([]byte, bool) {
	if !r.in(offset, n) {
		return nil, false
	}
	return r[offset : offset+n : offset+n], true
}

// records is count records of stride bytes each.
func (r ram) records(offset, count, stride uint64) ([]byte, bool) {
	if count > uint64(len(r))/stride {
		return nil, false
	}
	return r.Read(offset, count*stride)
}

func (r ram) Write(offset uint64, v []byte) bool {
	if !r.in(offset, uint64(len(v))) {
		return false
	}
	copy(r[offset:], v)
	return true
}

func (r ram) WriteUint8(offset uint64, v byte) bool {
	if !r.in(offset, 1) {
		return false
	}
	r[offset] = v
	return true
}

func (r ram) WriteUint32Le(offset uint64, v uint32) bool {
	if !r.in(offset, 4) {
		return false
	}
	binary.LittleEndian.PutUint32(r[offset:], v)
	return true
}

func (r ram) WriteUint64Le(offset, v uint64) bool {
	if !r.in(offset, 8) {
		return false
	}
	binary.LittleEndian.PutUint64(r[offset:], v)
	return true
}

// hostTime is how often the kernel called one function of the host and how
// long that took in all.
type hostTime struct {
	calls int
	bytes uint64
	d     time.Duration
}

type machine struct {
	mem   ram
	disks []*disk
	// spin has the first CPU look for a while, where it would idle, for a
	// request that a disk's worker is about to finish (awaitDisks).
	spin bool
	// The virtio devices, and what wakes the idle loop for them where the
	// kernel's memory is the kernel goroutine's alone.
	vio  *virtio.Bus
	bell *kernel.Bell
	irq  uint64 // where the kernel keeps the interrupts that the host raised
	// interruptFirst raises interrupts on the first CPU from any goroutine
	// (irqClock). With one CPU the kernel's atomic accesses are plain
	// ones, and the CPU raises them itself where it calls the host: held
	// keeps them until then (pollVirtio).
	interruptFirst func(bits uint32)
	held           atomic.Uint32
	boot           time.Time
	// Set by useCounter, else 0: nanoseconds per tick of the CPU's counter,
	// times 1<<32, and what the counter's time was at boot.
	tickScale, tickOffset uint64
	finished              chan error
}

// monotonic is the guest's monotonic clock, in nanoseconds since boot: the
// kernel's clocksource, and the counter of its tasks, whose vDSO adds what
// passed on it to the time that the kernel last took.
func (m *machine) monotonic() uint64 {
	if m.tickScale != 0 {
		return m.ticks() - m.tickOffset
	}
	return uint64(time.Since(m.boot))
}

// ticks makes nanoseconds of the CPU's counter, as the x86-64 vDSO does.
func (m *machine) ticks() uint64 {
	high, low := bits.Mul64(x64.Counter(), m.tickScale)
	return high<<32 | low>>32
}

// useCounter has the guest's clock go by the CPU's counter where programs may
// read it themselves: the vDSO then makes the same time of it without a trap.
// It returns what the kernel's command line needs for that, or nothing. A
// kernel that can do it has the parameter in its own command line.
func (m *machine) useCounter(vm accel.VM, cmdline string) string {
	c, ok := vm.(accel.CounterVM)
	if !ok || !strings.Contains(cmdline, " kw.tsc=") {
		return ""
	}
	scale := c.NativeCounter()
	if scale == 0 {
		return ""
	}
	now := m.monotonic()
	m.tickScale = scale
	m.tickOffset = m.ticks() - now
	return fmt.Sprintf(" kw.tsc=%d,%d", scale, m.tickOffset)
}

func knownDevice(n string) bool {
	switch n {
	case "wasm_switch_to", "wasm_dump_stacktrace", "wasm_mmio_read", "wasm_mmio_write":
		return true
	}
	return false
}

func (m *machine) device(name string, s []uint64) {
	if name == "wasm_dump_stacktrace" {
		m.mem.WriteUint8(s[0], 0)
	}
}

// A listener is the instance of a CPU, which waits as the kernel's CPUs
// wait for each other: for a notification at a word of the memory, while
// the word holds a value, for at most a while. It says whether a
// notification ended the wait. Asleep runs f, in which the CPU sleeps
// otherwise.
type listener interface {
	Sleep(at uint64, expected uint32, d time.Duration) bool
	Asleep(f func())
}

// raise sets bits in the kernel's word of interrupts from the host, which
// its CPUs change too.
func (m *machine) raise(bits uint32) { m.raiseAt(m.irq, bits) }

// raiseAt sets bits in the word of interrupts of one of the kernel's CPUs.
func (m *machine) raiseAt(word uint64, bits uint32) {
	if word != 0 && word%4 == 0 && m.mem.in(word, 4) {
		atomic.OrUint32((*uint32)(unsafe.Pointer(&m.mem[word])), bits)
	}
}

// ipiStop is the bit in a CPU's word of interrupts that has the kernel
// stop the CPU for good: what its CPUs send each other when it halts.
const ipiStop = 1 << 26

// pending says whether the kernel has an interrupt to take on its first
// CPU.
func (m *machine) pending() bool {
	return m.irq != 0 && m.irq%4 == 0 && m.mem.in(m.irq, 4) && atomic.LoadUint32((*uint32)(unsafe.Pointer(&m.mem[m.irq]))) != 0
}

// KernelBytes uses the release embedded in the executable by default.
func KernelBytes(path string) ([]byte, error) {
	if path == "" {
		return Bundle, nil
	}
	return os.ReadFile(path)
}
