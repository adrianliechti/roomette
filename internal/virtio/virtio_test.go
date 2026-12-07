package virtio

import (
	"encoding/binary"
	"testing"
)

// idle is a device that does nothing but keep the wake it was started with.
type idle struct {
	wake    func()
	started int
	stopped int
}

func (d *idle) ID() uint32       { return IDBalloon }
func (d *idle) Features() uint64 { return 1 << 5 }
func (d *idle) Config() []byte   { return []byte{1, 2, 3, 4, 5} }
func (d *idle) Queues() []uint16 { return []uint16{8, 16} }
func (d *idle) Start(_ uint64, _ []*Queue, w func()) {
	d.wake = w
	d.started++
}
func (d *idle) Kick(int) {}
func (d *idle) Serve()   {}
func (d *idle) Stop()    { d.stopped++ }

func read(b *Bus, off uint64) uint32 { return uint32(b.Read(0, Base+off, 4)) }
func write(b *Bus, off uint64, v uint32) bool {
	return b.Write(0, Base+off, 4, uint64(v))
}

// A device's registers as virtio-mmio has them: what it is, its features,
// which the driver may take only of, its configuration, its queues, and
// its status, with which the driver starts and resets it.
func TestRegisters(t *testing.T) {
	d := &idle{}
	mem := make([]byte, 1<<16)
	b := NewBus(mem, []Device{d}, func(int) {})
	for off, want := range map[uint64]uint32{regMagic: mmioMagic, regVersion: 2, regDeviceID: IDBalloon} {
		if got := read(b, off); got != want {
			t.Errorf("register %#x: %#x, not %#x", off, got, want)
		}
	}
	// The next device's window has none.
	if got := b.Read(0, Base+Window+regMagic, 4); got != 0 {
		t.Errorf("a second device: magic %#x", got)
	}
	write(b, regDeviceFeatSel, 0)
	low := read(b, regDeviceFeatures)
	write(b, regDeviceFeatSel, 1)
	high := read(b, regDeviceFeatures)
	if low != 1<<5|featureIndirect|featureEventIdx || high != 1 {
		t.Fatalf("features %#x %#x", high, low)
	}
	// A feature that the device does not offer is refused.
	write(b, regDriverFeatSel, 0)
	write(b, regDriverFeatures, low|1<<6)
	write(b, regDriverFeatSel, 1)
	write(b, regDriverFeatures, high)
	write(b, regStatus, statusFeaturesOK)
	if read(b, regStatus)&statusFeaturesOK != 0 {
		t.Fatal("the device took a feature that it does not offer")
	}
	// Nor does it work with them.
	write(b, regStatus, statusFeaturesOK|statusDriverOK)
	if d.started != 0 {
		t.Fatal("the device started with a feature that it does not offer")
	}
	write(b, regStatus, 0)
	write(b, regDriverFeatSel, 0)
	write(b, regDriverFeatures, low)
	write(b, regDriverFeatSel, 1)
	write(b, regDriverFeatures, high)
	write(b, regStatus, statusFeaturesOK)
	if read(b, regStatus)&statusFeaturesOK == 0 {
		t.Fatal("the device refused its own features")
	}
	// The configuration, at any size, with zeros past its end.
	if got := b.Read(0, Base+regConfig+1, 2); got != 0x0302 {
		t.Errorf("configuration at 1: %#x", got)
	}
	if got := b.Read(0, Base+regConfig+3, 4); got != 0x0504 {
		t.Errorf("configuration at 3: %#x", got)
	}
	// Queue 1: 16 entries at most; one of 12 is no queue, nor one out of
	// the memory.
	write(b, regQueueSel, 1)
	if n := read(b, regQueueNumMax); n != 16 {
		t.Fatalf("queue 1 has %d entries", n)
	}
	setQueue := func(n uint32, at uint64) bool {
		write(b, regQueueNum, n)
		for _, r := range []uint64{regQueueDescLow, regQueueDriverLow, regQueueDeviceLow} {
			write(b, r, uint32(at))
			write(b, r+4, uint32(at>>32))
			at += 1024
		}
		write(b, regQueueReady, 1)
		return read(b, regQueueReady) == 1
	}
	if setQueue(12, 4096) || setQueue(16, 1<<20) {
		t.Fatal("the device took a queue that is none")
	}
	if !setQueue(16, 4096) {
		t.Fatal("the device refused a queue")
	}
	write(b, regQueueSel, 2)
	if n := read(b, regQueueNumMax); n != 0 {
		t.Fatalf("queue 2 has %d entries", n)
	}
	write(b, regStatus, statusFeaturesOK|statusDriverOK)
	if d.started != 1 {
		t.Fatalf("started %d times", d.started)
	}
	// The interrupt status stays until the driver acknowledges it.
	b.slots[0].pending.Store(interruptRing)
	if read(b, regInterruptStatus) != interruptRing || read(b, regInterruptStatus) != interruptRing {
		t.Fatal("the interrupt status went before its acknowledgement")
	}
	write(b, regInterruptAck, interruptRing)
	if read(b, regInterruptStatus) != 0 {
		t.Fatal("the acknowledged interrupt is still pending")
	}
	write(b, regStatus, 0)
	if d.stopped != 1 || read(b, regStatus) != 0 {
		t.Fatalf("reset: stopped %d times, status %d", d.stopped, read(b, regStatus))
	}
	write(b, regQueueSel, 1)
	if read(b, regQueueReady) != 0 {
		t.Fatal("a queue is ready after a reset")
	}
}

// A device's goroutine may call wake after the guest ended and its memory
// is gone: the bus has no CPU woken then.
func TestWakeAfterClose(t *testing.T) {
	d := &idle{}
	kicks := 0
	b := NewBus(make([]byte, 4096), []Device{d}, func(int) { kicks++ })
	write(b, regDriverFeatSel, 1)
	write(b, regDriverFeatures, 1) // VIRTIO_F_VERSION_1
	write(b, regStatus, statusFeaturesOK|statusDriverOK)
	if d.wake == nil {
		t.Fatal("the device was not started")
	}
	d.wake()
	if kicks != 1 || !b.Waiting() {
		t.Fatalf("%d kicks, waiting %v", kicks, b.Waiting())
	}
	b.Close()
	d.wake()
	if kicks != 1 {
		t.Fatalf("a wake after Close kicked a CPU: %d kicks", kicks)
	}
}

// ring is a driver's split virtqueue of n entries in mem: the descriptors
// at 0, the available ring at 4096 and the used ring at 8192.
type ring struct {
	mem   []byte
	n     uint16
	avail uint16
}

const ringDesc, ringAvail, ringUsed = 0, 4096, 8192

// add makes a chain of one buffer available, and says whether the driver
// notifies the device of it: always, or with event indices if the device
// asked for this one.
func (r *ring) add(event bool) bool {
	le := binary.LittleEndian
	d := uint64(r.avail % r.n)
	le.PutUint64(r.mem[ringDesc+16*d:], 0x10000)
	le.PutUint32(r.mem[ringDesc+16*d+8:], 64)
	le.PutUint16(r.mem[ringAvail+4+2*d:], uint16(d))
	old := r.avail
	r.avail++
	le.PutUint16(r.mem[ringAvail+2:], r.avail)
	if !event {
		return true
	}
	at := le.Uint16(r.mem[ringUsed+4+8*uint64(r.n):])
	return r.avail-at-1 < r.avail-old
}

// usedEvent asks to be interrupted after the used chain of that index.
func (r *ring) usedEvent(i uint16) {
	binary.LittleEndian.PutUint16(r.mem[ringAvail+4+2*uint64(r.n):], i)
}

// With event indices the driver notifies the device of the first chain
// that it makes available after the device took all, and of no other, and
// the device interrupts the driver once the chain that it asked about is
// used.
func TestEventIndex(t *testing.T) {
	mem := make([]byte, 1<<17)
	r := &ring{mem: mem, n: 8}
	for _, event := range []bool{false, true} {
		q := &Queue{slot: &slot{}}
		q.set(mem, uint32(r.n), ringDesc, ringAvail, ringUsed, event)
		clear(mem[:3*4096])
		r.avail = 0
		var c Chain
		if q.Pop(&c) {
			t.Fatal("a chain from an empty ring")
		}
		// The device took all: the next chain is notified, the one after
		// it not, until the device took all again.
		if !r.add(event) || r.add(event) != !event {
			t.Fatalf("event %v: notified wrongly", event)
		}
		for i := 0; i < 2; i++ {
			if !q.Pop(&c) || c.Head != uint16(i) || len(c.Out) != 1 || len(c.Out[0]) != 64 {
				t.Fatalf("event %v: chain %d: %+v", event, i, c)
			}
		}
		if q.Pop(&c) || !r.add(event) {
			t.Fatalf("event %v: the chain after the device took all was not notified", event)
		}
		// Undone: the device asks for no chain that it has.
		q.Pop(&c)
		q.Undo()
		if r.add(event) != !event {
			t.Fatalf("event %v: notified of a chain while the device had one", event)
		}

		// Interrupts: after the third used chain only.
		r.usedEvent(2)
		q.slot.pending.Store(0)
		interrupted := func() bool {
			was := q.slot.pending.Load() != 0
			q.slot.pending.Store(0)
			return was
		}
		for i, want := range []bool{!event, !event, true, !event} {
			q.Push(uint16(i), 0)
			q.Interrupt()
			if interrupted() != want {
				t.Errorf("event %v: used chain %d: interrupt %v", event, i, !want)
			}
		}
		// Several at once that pass the index: one interrupt.
		r.usedEvent(5)
		q.PushAll([]Used{{Head: 4}, {Head: 5}, {Head: 6}})
		q.Interrupt()
		if !interrupted() {
			t.Errorf("event %v: no interrupt for chains that passed the index", event)
		}
		q.Interrupt()
		if interrupted() && event {
			t.Error("an interrupt without a used chain")
		}
	}
}
