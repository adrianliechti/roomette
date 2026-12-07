// Package virtio is the host's side of the kernel's virtio devices: the
// virtio-mmio devices (virtio 1.2, 4.2) that the kernel's stock drivers
// find, and their queues, which are rings in the guest's memory that the
// host reads and fills in place.
//
// The kernel reaches a device's registers through two of the host's
// imports, a read and a write at an address from Base on, where each device
// has Window bytes of them: its ID and features, each queue's size and
// rings, its status, the notification that a queue has buffers, the
// interrupt's status and its acknowledgement, and the device's
// configuration. A Bus answers those for its devices. A device takes the
// buffers of a queue (Queue.Pop), reads and writes them, returns them
// (Queue.Push) and interrupts the driver (Queue.Interrupt).
//
// A queue belongs to the kernel's CPUs: a device touches it only where one
// of them called the host, which is where the Bus calls the device (Kick
// and Serve). Whatever else has work for a queue, such as a goroutine that
// writes to a socket of the guest, keeps it and calls the wake function that
// Start gave the device: a CPU of the guest then calls Serve.
//
// The interrupt is the machine's to raise, and on the CPU that the Bus
// answered: Write and Poll say whether a device returned buffers during
// the call. What a device did for a CPU's notification so ends on that CPU,
// which then runs the driver's completion and the task that waits for it.
package virtio

import (
	"sync"
	"sync/atomic"
)

// The virtio IDs of the devices that Roomette has.
const (
	IDNet     = 1  // virtio-net
	IDBlock   = 2  // virtio-blk
	IDConsole = 3  // virtio-console
	IDEntropy = 4  // virtio-rng
	IDBalloon = 5  // virtio-balloon
	IDSocket  = 19 // virtio-vsock
	IDFS      = 26 // virtio-fs
)

// The features of every device: the transport's own.
const (
	featureIndirect = 1 << 28 // VIRTIO_RING_F_INDIRECT_DESC
	featureEventIdx = 1 << 29 // VIRTIO_RING_F_EVENT_IDX
	featureVersion1 = 1 << 32 // VIRTIO_F_VERSION_1
)

// The bits of a device's status that the host looks at.
const (
	statusDriverOK   = 4
	statusFeaturesOK = 8
)

// The interrupt status: the driver has buffers to take back, or the
// device's configuration changed.
const (
	interruptRing   = 1 << 0
	interruptConfig = 1 << 1
)

// A Device is a virtio device as the host implements it. The Bus calls it
// on the CPUs of the guest, and on several of them at once.
type Device interface {
	// ID is the device's virtio ID.
	ID() uint32
	// Features is what the device offers of its own feature bits.
	Features() uint64
	// Config is the device's configuration space, which the driver reads.
	Config() []byte
	// Queues is the size of each of the device's queues.
	Queues() []uint16
	// Start has the device work: the driver set it up, with the features
	// it took and with the queues, of which one that the driver left out
	// is not ready (Queue.Ready). wake has a CPU of the guest call Serve
	// soon, and may be called from any goroutine.
	Start(features uint64, queues []*Queue, wake func())
	// Kick says that the driver added buffers to queue i.
	Kick(i int)
	// Serve is where the device does what it called wake for.
	Serve()
	// Stop ends the device's work: the driver reset it, or the guest
	// ended. The queues are gone.
	Stop()
}

// A ConfigChanger is a Device whose configuration changes while the driver
// has it. The Bus asks it after each Serve, and tells the driver to read
// the configuration again if it says so: a device calls wake for that.
type ConfigChanger interface {
	// ConfigChanged says whether the configuration changed since the
	// last call.
	ConfigChanged() bool
}

// A Bus is the devices of one guest.
type Bus struct {
	mem   []byte
	slots []*slot
	// kick has a CPU of the guest call Poll or read an interrupt status
	// soon, from any goroutine: the CPU of that number, if the host can
	// choose.
	kick func(cpu int)
	// closing keeps the wakes that are under way apart from Close, after
	// which nothing of the guest is there to wake: its memory may be gone.
	closing sync.RWMutex
	// +checklocks:closing
	closed bool
}

type slot struct {
	bus *Bus
	dev Device
	// mu keeps the driver's changes of the device (a reset, a queue) apart
	// from the device's work on it, which several CPUs do at once. It also
	// keeps the registers below.
	mu    sync.RWMutex
	sizes []uint16
	// +checklocks:mu
	queues []*Queue
	// +checklocks:mu
	live bool
	// +checklocks:mu
	regs registers
	// pending is the interrupt status that the kernel's handler takes;
	// irq, that no CPU was told of it yet; work, that the device called
	// wake; generation, how often the configuration changed.
	pending    atomic.Uint32
	generation atomic.Uint32
	irq        atomic.Bool
	work       atomic.Bool
	// last is the CPU that notified the device last: where it is woken
	// next. What a device does for a guest's program by itself, such as
	// taking a packet for it, so ends where the program most likely runs.
	last atomic.Int32
}

// NewBus is the bus of devices for a guest whose memory is mem. kick has a
// CPU of the guest call Poll or read an interrupt status soon and is called
// from any goroutine, with the number of the CPU that it is best to be.
func NewBus(mem []byte, devices []Device, kick func(cpu int)) *Bus {
	b := &Bus{mem: mem, kick: kick}
	for _, d := range devices {
		b.slots = append(b.slots, &slot{bus: b, dev: d, sizes: d.Queues()})
	}
	return b
}

// start has the device work: the driver set it up. The caller holds mu.
//
// +checklocks:s.mu
func (s *slot) start() {
	for len(s.queues) < len(s.sizes) {
		s.queues = append(s.queues, &Queue{slot: s})
	}
	s.live = true
	s.dev.Start(s.regs.accepted, s.queues, s.wake)
}

// reset is the device as it was before the driver found it. The caller
// holds mu.
//
// +checklocks:s.mu
func (s *slot) reset() {
	if s.live {
		s.live = false
		s.dev.Stop()
	}
	for _, q := range s.queues {
		q.set(nil, 0, 0, 0, 0, false)
	}
	s.queues = nil
	s.regs = registers{}
	s.pending.Store(0)
	s.irq.Store(false)
	s.work.Store(false)
}

// wake is what a device calls, from any goroutine and for as long as it
// likes: a goroutine may have taken it just before the device stopped.
func (s *slot) wake() {
	b := s.bus
	b.closing.RLock()
	defer b.closing.RUnlock()
	if b.closed {
		return
	}
	s.work.Store(true)
	b.kick(int(s.last.Load()))
}

// within says whether length bytes at at are in a memory of size bytes.
func within(at, length, size uint64) bool { return length <= size && at <= size-length }

// setQueue has queue q of n entries and its rings at these addresses of
// the guest's memory, or with n 0 no longer in use, and says whether the
// driver's values make a queue. The caller holds mu.
//
// +checklocks:s.mu
func (s *slot) setQueue(q int, n uint32, desc, avail, used uint64) bool {
	if q >= len(s.sizes) || s.live && n != 0 {
		return false
	}
	for len(s.queues) <= q {
		s.queues = append(s.queues, &Queue{slot: s})
	}
	if n == 0 {
		s.queues[q].set(nil, 0, 0, 0, 0, false)
		return true
	}
	mem := s.bus.mem
	size := uint64(len(mem))
	// With event indices each ring has 16 bits more, which the host reads
	// and writes in the word that has them.
	event := s.regs.accepted&featureEventIdx != 0
	more := uint64(2)
	if event {
		more = 4
	}
	if n > uint32(s.sizes[q]) || n&(n-1) != 0 || desc%8 != 0 || avail%4 != 0 || used%4 != 0 ||
		!within(desc, 16*uint64(n), size) || !within(avail, 4+more+2*uint64(n), size) || !within(used, 4+more+8*uint64(n), size) {
		return false
	}
	s.queues[q].set(mem, n, desc, avail, used, event)
	return true
}

// notify is the driver's notification, on the CPU of that number, that it
// added buffers to queue q. It says whether to interrupt that CPU: the
// device returned buffers.
func (s *slot) notify(cpu int, q uint64) bool {
	if int(s.last.Load()) != cpu {
		s.last.Store(int32(cpu))
	}
	s.mu.RLock()
	if s.live && q < uint64(len(s.queues)) {
		s.dev.Kick(int(q))
	}
	s.mu.RUnlock()
	return s.irq.Swap(false)
}

// serve has the device do what it called wake for, and says whether it had.
func (s *slot) serve() bool {
	if !s.work.Swap(false) {
		return false
	}
	s.mu.RLock()
	if s.live {
		s.dev.Serve()
		if c, ok := s.dev.(ConfigChanger); ok && c.ConfigChanged() {
			s.generation.Add(1)
			s.pending.Or(interruptConfig)
			s.irq.Store(true)
		}
	}
	s.mu.RUnlock()
	return true
}

// Waiting says whether a device called wake and was not served since.
func (b *Bus) Waiting() bool {
	for _, s := range b.slots {
		if s.work.Load() {
			return true
		}
	}
	return false
}

// Poll serves the devices that called wake, and says whether to interrupt
// the CPU that called it: a device returned buffers. It is for a CPU of the
// guest where it calls the host anyway, such as where it idles.
func (b *Bus) Poll() bool {
	irq := false
	for _, s := range b.slots {
		if s.serve() && s.irq.Swap(false) {
			irq = true
		}
	}
	return irq
}

// Close stops the devices: the guest ended. No wake is under way when it
// returns, and none comes after.
func (b *Bus) Close() {
	b.closing.Lock()
	b.closed = true
	b.closing.Unlock()
	for _, s := range b.slots {
		s.mu.Lock()
		s.reset()
		s.mu.Unlock()
	}
}
