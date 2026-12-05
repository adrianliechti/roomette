// Package roomette runs a Linux guest inside a Go process.
package roomette

import (
	"context"
	_ "embed"
	"encoding/binary"
	"io"
	"math"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/virtio"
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

type Config struct {
	Kernel    []byte
	InitFiles map[string][]byte
	Disks     []Disk
	Console   io.Writer
	Network   *Network
	// Sockets is the guest's AF_VSOCK device: streams between programs of
	// the guest and the host, with no network between them (vsock.New).
	// Without it the guest has no such sockets.
	Sockets *vsock.Device
	// Shares are the file systems of the host that the guest mounts, each
	// by its tag: mount -t virtiofs TAG DIRECTORY.
	Shares []Share
	// Memory is the guest's memory in bytes: a multiple of 64 KiB, from
	// MinMemory to MaxMemory. 0 means DefaultMemory. Only the pages the
	// guest touches take the host's memory.
	Memory int64
	// CPUs is how many CPUs the guest has, from 1 to MaxCPUs. 0 means 1.
	// More than one take a kernel that is built for several, as Bundle
	// is. Each CPU is a thread of the host, and the kernel and the guest's
	// programs run on all of them at once. The programs take turns
	// instead where the host has no translator for them, and those for
	// x86-64 do on an ARM64 host.
	CPUs int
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

func (r ram) ReadUint32Le(offset uint64) (uint32, bool) {
	if !r.in(offset, 4) {
		return 0, false
	}
	return binary.LittleEndian.Uint32(r[offset:]), true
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
	blk   blockIO
	net   *Network
	// The virtio devices, and what wakes the idle loop for them where the
	// kernel's memory is the kernel goroutine's alone.
	vio      *virtio.Bus
	vioWake  chan struct{}
	irq      uint64 // where the kernel keeps the interrupts that the host raised
	boot     time.Time
	finished chan error
}

func knownDevice(n string) bool {
	switch n {
	case "wasm_switch_to", "wasm_snapshot_point", "wasm_dump_stacktrace":
		return true
	}
	for _, d := range []string{"block_", "console_", "net_", "virtio_"} {
		if strings.HasPrefix(n, "wasm_driver_"+d) {
			return true
		}
	}
	return false
}
func (m *machine) device(name string, s []uint64) {
	switch name {
	case "wasm_driver_block_info":
		m.blockInfo(s)
	case "wasm_driver_block_submit":
		m.submit(s)
	case "wasm_driver_block_reap":
		s[0] = m.reap()
	case "wasm_driver_net_init", "wasm_driver_net_send", "wasm_driver_net_rx_len", "wasm_driver_net_recv":
		m.network(name, s)
	case "wasm_dump_stacktrace":
		m.mem.WriteUint8(s[0], 0)
	case "wasm_driver_console_size":
		s[0] = 80 | 24<<16
	case "wasm_driver_virtio_init":
		// A machine without virtio devices: the kernel makes no other
		// call for them.
		s[0] = ^uint64(18) // -ENODEV
	default:
		// Remaining imports query inactive devices.
		if len(s) > 0 {
			s[0] = 0
		}
	}
}

// A listener waits as the kernel's CPUs wait for each other: for a
// notification at an address of the memory.
type listener interface {
	Listen(at uint64) <-chan struct{}
	Unlisten(at uint64)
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

// poll_oneoff is the kernel idle loop. A device interrupt wakes it even
// when the requested clock timeout has not expired, a finished disk request
// among them, and so does, with idle, another CPU's interrupt for the one
// that is idle: what it notifies the kernel's word of interrupts of.
func (m *machine) poll(ctx context.Context, idle listener, subs, events, n, count uint64) uint32 {
	if n == 0 {
		return wasiInvalid
	}
	subscriptions, ok := m.mem.records(subs, n, 48)
	event, valid := m.mem.Read(events, 32)
	if !ok || !valid || !m.mem.WriteUint32Le(count, 0) {
		return wasiFault
	}
	var clock []byte
	shortest := time.Duration(math.MaxInt64)
	for len(subscriptions) > 0 {
		sub := subscriptions[:48]
		subscriptions = subscriptions[48:]
		if sub[8] != 0 {
			continue
		}
		ns := binary.LittleEndian.Uint64(sub[24:])
		if binary.LittleEndian.Uint16(sub[40:])&1 != 0 {
			now := uint64(time.Since(m.boot))
			if binary.LittleEndian.Uint32(sub[16:]) == 0 {
				now = uint64(time.Now().UnixNano())
			}
			ns -= min(ns, now)
		}
		delay := time.Duration(min(ns, math.MaxInt64))
		if delay <= shortest {
			shortest, clock = delay, sub
		}
	}
	if shortest > 0 && m.awaitBlock() {
		return 0
	}
	if m.vio.Waiting() {
		m.pollVirtio()
		return 0
	}
	var notify <-chan struct{}
	if m.net != nil {
		// Frames that the kernel has the interrupt for and did not look
		// at are no reason not to sleep.
		if !m.net.told && len(m.net.peek()) > 0 {
			m.raiseNetworkIRQ()
			return 0
		}
		notify = m.net.wake
	}
	if shortest > 0 {
		var wake <-chan struct{}
		if idle != nil {
			wake = idle.Listen(m.irq)
			defer idle.Unlisten(m.irq)
			if m.pending() {
				return 0
			}
		}
		t := time.NewTimer(shortest)
		defer t.Stop()
		select {
		case <-ctx.Done():
			runtime.Goexit()
		case <-notify:
			m.raiseNetworkIRQ()
			return 0
		case <-m.blk.wake:
			m.raiseBlockIRQ()
			return 0
		case <-m.vioWake:
			m.pollVirtio()
			return 0
		case <-wake:
			return 0
		case <-t.C:
		}
	}
	if clock != nil {
		copy(event, clock[:8]) // userdata
		clear(event[8:])
		m.mem.WriteUint32Le(count, 1)
	}
	return 0
}

// KernelBytes uses the release embedded in the executable by default.
func KernelBytes(path string) ([]byte, error) {
	if path == "" {
		return Bundle, nil
	}
	return os.ReadFile(path)
}
