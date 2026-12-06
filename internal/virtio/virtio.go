// Package virtio is the host's side of the kernel's virtio transport
// (kwvirtio.c): the devices that the kernel's stock virtio drivers find, and
// their queues, which are rings in the guest's memory that the host reads
// and fills in place.
//
// The kernel reaches a device through the host's imports, where a machine
// has registers: its ID and features, its configuration, its status, each
// queue's size and rings, and the notification that a queue has buffers. A
// Bus answers those for its devices. A device takes the buffers of a queue
// (Queue.Pop), reads and writes them, returns them (Queue.Push) and
// interrupts the driver (Queue.Interrupt).
//
// A queue belongs to the kernel's CPUs: a device touches it only where one
// of them called the host, which is where the Bus calls the device (Kick
// and Serve). Whatever else has work for a queue, such as a goroutine that
// writes to a socket of the guest, keeps it and calls the wake function that
// Start gave the device: a CPU of the guest then calls Serve.
//
// The interrupt is the machine's to raise, and on the CPU that the Bus
// answered: Notify and Poll say whether a device returned buffers during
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
	IDBalloon = 5  // virtio-balloon
	IDSocket  = 19 // virtio-vsock
	IDFS      = 26 // virtio-fs
)

// The features of every device: the transport's own.
const (
	featureIndirect = 1 << 28 // VIRTIO_RING_F_INDIRECT_DESC
	featureVersion1 = 1 << 32 // VIRTIO_F_VERSION_1
)

// The bits of a device's status that the host looks at.
const statusDriverOK = 4

// What Interrupt reports, as kwvirtio.c has it: the driver has buffers to
// take back, and the host did work during the call, which makes the
// interrupt one that was not spurious even when no buffer came back.
const (
	interruptRing = 1 << 0
	interruptHost = 1 << 2
)

// AnyCPU is what Init adds to a device's ID: every CPU of the kernel may
// call the host's imports for it, and none of them goes through the first.
const AnyCPU = 1 << 30

// The kernel's errors that the imports answer with.
const (
	errInvalid  = -22
	errNoDevice = -19
)

// A Device is a virtio device as the host implements it. The Bus calls it
// on the CPUs of the guest, and on several of them at once.
type Device interface {
	// ID is the device's virtio ID.
	ID() uint32
	// Features is what the device offers of its own feature bits.
	Features() uint64
	// Config copies the configuration space from offset on into p. What
	// lies past its end stays zero.
	Config(offset uint32, p []byte)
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

// A Bus is the devices of one guest.
type Bus struct {
	mem   []byte
	slots []*slot
	// kick has a CPU of the guest call Poll or Interrupt soon, from any
	// goroutine: the CPU of that number, if the host can choose.
	kick func(cpu int)
	// work says that a device called wake and was not served since.
	work atomic.Bool
	// closing keeps the wakes that are under way apart from Close, after
	// which nothing of the guest is there to wake: its memory may be gone.
	closing sync.RWMutex
	closed  bool
}

type slot struct {
	bus *Bus
	dev Device
	// mu keeps the driver's changes of the device (a reset, a queue) apart
	// from the device's work on it, which several CPUs do at once.
	mu       sync.RWMutex
	features uint64
	status   uint8
	live     bool
	sizes    []uint16
	queues   []*Queue
	// pending is the interrupt status that the kernel's handler takes;
	// irq, that no CPU was told of it yet; work, that the device called
	// wake.
	pending atomic.Uint32
	irq     atomic.Bool
	work    atomic.Bool
	// last is the CPU that notified the device last: where it is woken
	// next. What a device does for a guest's program by itself, such as
	// taking a packet for it, so ends where the program most likely runs.
	last atomic.Int32
}

// NewBus is the bus of devices for a guest whose memory is mem. kick has a
// CPU of the guest call Poll or Interrupt soon and is called from any
// goroutine, with the number of the CPU that it is best to be.
func NewBus(mem []byte, devices []Device, kick func(cpu int)) *Bus {
	b := &Bus{mem: mem, kick: kick}
	for _, d := range devices {
		b.slots = append(b.slots, &slot{bus: b, dev: d, sizes: d.Queues()})
	}
	return b
}

func (b *Bus) slot(i uint64) *slot {
	if b == nil || i >= uint64(len(b.slots)) {
		return nil
	}
	return b.slots[i]
}

// Init is wasm_driver_virtio_init: the ID of device i, with AnyCPU, or that
// there is none.
func (b *Bus) Init(i uint64) int32 {
	s := b.slot(i)
	if s == nil {
		return errNoDevice
	}
	return int32(s.dev.ID() | AnyCPU)
}

// Features is wasm_driver_virtio_features.
func (b *Bus) Features(i uint64) uint64 {
	s := b.slot(i)
	if s == nil {
		return 0
	}
	return s.dev.Features() | featureVersion1 | featureIndirect
}

// SetFeatures is wasm_driver_virtio_set_features: what the driver took of
// the features.
func (b *Bus) SetFeatures(i, features uint64) int32 {
	s := b.slot(i)
	if s == nil || features&^b.Features(i) != 0 || features&featureVersion1 == 0 {
		return errInvalid
	}
	s.mu.Lock()
	s.features = features
	s.mu.Unlock()
	return 0
}

// Config is wasm_driver_virtio_config: n bytes of the configuration space
// at offset, copied to the kernel's buffer at p. Neither device has
// configuration that the driver writes.
func (b *Bus) Config(i, offset, p, n, write uint64) {
	s := b.slot(i)
	if s == nil || write != 0 || n > uint64(len(b.mem)) || p > uint64(len(b.mem))-n || offset > 1<<16 {
		return
	}
	buf := b.mem[p : p+n]
	clear(buf)
	s.dev.Config(uint32(offset), buf)
}

// Status is wasm_driver_virtio_status: the driver's status byte, with which
// it resets the device (0) and says that it is set up (DRIVER_OK).
func (b *Bus) Status(i, status uint64) {
	s := b.slot(i)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if status == 0 {
		s.reset()
		return
	}
	s.status = uint8(status)
	if status&statusDriverOK != 0 && !s.live {
		for len(s.queues) < len(s.sizes) {
			s.queues = append(s.queues, &Queue{slot: s})
		}
		s.live = true
		s.dev.Start(s.features, s.queues, s.wake)
	}
}

// reset is the device as it was before the driver found it.
func (s *slot) reset() {
	if s.live {
		s.live = false
		s.dev.Stop()
	}
	for _, q := range s.queues {
		q.set(nil, 0, 0, 0, 0)
	}
	s.queues, s.features, s.status = nil, 0, 0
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
	b.work.Store(true)
	b.kick(int(s.last.Load()))
}

// QueueMax is wasm_driver_virtio_queue_max: the size of queue q, or 0 where
// the device has no such queue.
func (b *Bus) QueueMax(i, q uint64) uint32 {
	s := b.slot(i)
	if s == nil || q >= uint64(len(s.sizes)) {
		return 0
	}
	return uint32(s.sizes[q])
}

// QueueSet is wasm_driver_virtio_queue_set: queue q has n entries and its
// rings at these addresses of the guest's memory, or with n 0 is no longer
// in use.
func (b *Bus) QueueSet(i, q, n, desc, avail, used uint64) int32 {
	s := b.slot(i)
	if s == nil || q >= uint64(len(s.sizes)) {
		return errInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live && n != 0 {
		return errInvalid
	}
	for uint64(len(s.queues)) <= q {
		s.queues = append(s.queues, &Queue{slot: s})
	}
	if n == 0 {
		s.queues[q].set(nil, 0, 0, 0, 0)
		return 0
	}
	size := uint64(len(b.mem))
	in := func(at, length uint64) bool { return length <= size && at <= size-length }
	if n > uint64(s.sizes[q]) || n&(n-1) != 0 || desc%8 != 0 || avail%4 != 0 || used%4 != 0 ||
		!in(desc, 16*n) || !in(avail, 6+2*n) || !in(used, 6+8*n) {
		return errInvalid
	}
	s.queues[q].set(b.mem, uint32(n), desc, avail, used)
	return 0
}

// Notify is wasm_driver_virtio_notify, on the CPU of that number: the driver
// added buffers to queue q. It says whether to interrupt the CPU that called
// it: the device returned buffers.
func (b *Bus) Notify(cpu int, i, q uint64) bool {
	s := b.slot(i)
	if s == nil {
		return false
	}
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

// Interrupt is wasm_driver_virtio_interrupt, which the kernel's handler
// calls for each device: the device's interrupt status, which the call
// clears. A device that called wake is served first.
func (b *Bus) Interrupt(i uint64) uint32 {
	s := b.slot(i)
	if s == nil {
		return 0
	}
	var host uint32
	if s.serve() {
		host = interruptHost
	}
	// The CPU that asks is the one that is told.
	s.irq.Store(false)
	return s.pending.Swap(0) | host
}

// serve has the device do what it called wake for, and says whether it had.
func (s *slot) serve() bool {
	if !s.work.Swap(false) {
		return false
	}
	s.mu.RLock()
	if s.live {
		s.dev.Serve()
	}
	s.mu.RUnlock()
	return true
}

// Waiting says whether a device called wake and was not served since.
func (b *Bus) Waiting() bool { return b != nil && b.work.Load() }

// Poll serves the devices that called wake, and says whether to interrupt
// the CPU that called it: a device returned buffers. It is for a CPU of the
// guest where it calls the host anyway, such as where it idles.
func (b *Bus) Poll() bool {
	if b == nil || !b.work.Swap(false) {
		return false
	}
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
	if b == nil {
		return
	}
	b.closing.Lock()
	b.closed = true
	b.closing.Unlock()
	for _, s := range b.slots {
		s.mu.Lock()
		s.reset()
		s.mu.Unlock()
	}
}
