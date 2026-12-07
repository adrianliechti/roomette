// Package virtiotest is a driver's side of a virtio device, for the tests
// of the host's devices: it sets a device up as the kernel's virtio-mmio
// driver does, through its registers, with queues in a memory of its own,
// sends it requests and takes what the device returns.
package virtiotest

import (
	"encoding/binary"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/virtio"
)

// A Driver is a device's driver. It is for one goroutine.
type Driver struct {
	// Mem is the guest's memory: the queues, and the buffers of Add.
	Mem []byte
	// Features is what the driver took of the device's features.
	Features uint64
	// Woken has a value whenever the device asks for a CPU (Serve).
	Woken chan struct{}

	t      testing.TB
	bus    *virtio.Bus
	next   uint64
	queues []*queue
}

type queue struct {
	n                 uint16
	desc, avail, used uint64
	free              []uint16
	sent, seen        uint16
}

// A Request is a chain that the driver sent: its head, and the buffers
// that the device writes, which are in Mem.
type Request struct {
	Head uint16
	In   [][]byte
}

// The registers that the driver uses, as in the kernel's virtio_mmio.h.
const (
	regMagic           = 0x000
	regVersion         = 0x004
	regDeviceID        = 0x008
	regDeviceFeatures  = 0x010
	regDeviceFeatSel   = 0x014
	regDriverFeatures  = 0x020
	regDriverFeatSel   = 0x024
	regQueueSel        = 0x030
	regQueueNumMax     = 0x034
	regQueueNum        = 0x038
	regQueueReady      = 0x044
	regQueueNotify     = 0x050
	regInterruptStatus = 0x060
	regInterruptAck    = 0x064
	regStatus          = 0x070
	regQueueDescLow    = 0x080
	regQueueDescHigh   = 0x084
	regQueueDriverLow  = 0x090
	regQueueDriverHigh = 0x094
	regQueueDeviceLow  = 0x0a0
	regQueueDeviceHigh = 0x0a4
	regConfigGen       = 0x0fc
	regConfig          = 0x100

	statusAcknowledge = 1
	statusDriver      = 2
	statusDriverOK    = 4
	statusFeaturesOK  = 8

	featureEventIdx = 1 << 29
)

func (d *Driver) read(off uint64) uint32 { return uint32(d.bus.Read(0, virtio.Base+off, 4)) }

func (d *Driver) write(off uint64, v uint32) bool {
	return d.bus.Write(0, virtio.Base+off, 4, uint64(v))
}

// New sets dev up with a memory of size bytes and the features that it
// offers.
func New(t testing.TB, dev virtio.Device, size int) *Driver {
	t.Helper()
	d := &Driver{Mem: make([]byte, size), Woken: make(chan struct{}, 1), t: t, next: 4096}
	d.bus = virtio.NewBus(d.Mem, []virtio.Device{dev}, func(int) {
		select {
		case d.Woken <- struct{}{}:
		default:
		}
	})
	t.Cleanup(d.bus.Close)
	if d.read(regMagic) != 0x74726976 || d.read(regVersion) != 2 || d.read(regDeviceID) != dev.ID() {
		t.Fatalf("the bus has no virtio-mmio device %d", dev.ID())
	}
	d.write(regStatus, statusAcknowledge|statusDriver)
	for sel := uint32(0); sel < 2; sel++ {
		d.write(regDeviceFeatSel, sel)
		d.Features |= uint64(d.read(regDeviceFeatures)) << (32 * sel)
	}
	for sel := uint32(0); sel < 2; sel++ {
		d.write(regDriverFeatSel, sel)
		d.write(regDriverFeatures, uint32(d.Features>>(32*sel)))
	}
	d.write(regStatus, statusAcknowledge|statusDriver|statusFeaturesOK)
	if d.read(regStatus)&statusFeaturesOK == 0 {
		t.Fatal("the device refused its own features")
	}
	for i := uint32(0); ; i++ {
		d.write(regQueueSel, i)
		n := d.read(regQueueNumMax)
		if n == 0 {
			break
		}
		q := &queue{n: uint16(n)}
		q.desc, _ = d.Alloc(16 * int(n))
		q.avail, _ = d.Alloc(6 + 2*int(n))
		q.used, _ = d.Alloc(6 + 8*int(n))
		for j := uint16(0); j < q.n; j++ {
			q.free = append(q.free, j)
		}
		d.write(regQueueNum, n)
		for _, r := range []struct {
			low  uint64
			addr uint64
		}{{regQueueDescLow, q.desc}, {regQueueDriverLow, q.avail}, {regQueueDeviceLow, q.used}} {
			d.write(r.low, uint32(r.addr))
			d.write(r.low+4, uint32(r.addr>>32))
		}
		d.write(regQueueReady, 1)
		if d.read(regQueueReady) != 1 {
			t.Fatalf("queue %d is not ready", i)
		}
		d.queues = append(d.queues, q)
	}
	d.write(regStatus, statusAcknowledge|statusDriver|statusFeaturesOK|statusDriverOK)
	return d
}

// Alloc takes n bytes of the memory, at a multiple of 8.
func (d *Driver) Alloc(n int) (uint64, []byte) {
	d.t.Helper()
	at := d.next
	d.next = (at + uint64(n) + 7) &^ 7
	if d.next > uint64(len(d.Mem)) {
		d.t.Fatalf("the test's memory of %d bytes is full", len(d.Mem))
	}
	return at, d.Mem[at : at+uint64(n) : at+uint64(n)]
}

// Config reads n bytes of the device's configuration at offset, a byte at
// a time.
func (d *Driver) Config(offset, n int) []byte {
	buf := make([]byte, n)
	for i := range buf {
		buf[i] = byte(d.bus.Read(0, virtio.Base+regConfig+uint64(offset+i), 1))
	}
	return buf
}

// Interrupt reads why the device interrupts, as the kernel's handler does,
// and acknowledges it: 1 for buffers that it returned, 2 for a change of
// its configuration.
func (d *Driver) Interrupt() uint32 {
	status := d.read(regInterruptStatus)
	d.write(regInterruptAck, status)
	return status
}

// Generation is what the device counts up as its configuration changes.
func (d *Driver) Generation() uint32 { return d.read(regConfigGen) }

// Add makes a chain available on queue q: buffers with what out has, then
// buffers of the sizes in for the device to write. The buffers are apart
// in memory, as a driver's are.
func (d *Driver) Add(q int, out [][]byte, in ...int) *Request {
	d.t.Helper()
	vq := d.queues[q]
	if len(out)+len(in) > len(vq.free) || len(out)+len(in) == 0 {
		d.t.Fatalf("queue %d has %d descriptors free for %d buffers", q, len(vq.free), len(out)+len(in))
	}
	r := &Request{}
	var last uint64
	put := func(addr uint64, n int, write bool) {
		i := vq.free[0]
		vq.free = vq.free[1:]
		at := vq.desc + 16*uint64(i)
		binary.LittleEndian.PutUint64(d.Mem[at:], addr)
		binary.LittleEndian.PutUint32(d.Mem[at+8:], uint32(n))
		flags := uint16(0)
		if write {
			flags = 2
		}
		binary.LittleEndian.PutUint16(d.Mem[at+12:], flags)
		if last != 0 {
			binary.LittleEndian.PutUint16(d.Mem[last+12:], binary.LittleEndian.Uint16(d.Mem[last+12:])|1)
			binary.LittleEndian.PutUint16(d.Mem[last+14:], i)
		} else {
			r.Head = i
		}
		last = at
	}
	for _, b := range out {
		// A gap, so that no two buffers are one to the device.
		d.Alloc(8)
		addr, buf := d.Alloc(len(b))
		copy(buf, b)
		put(addr, len(b), false)
	}
	for _, n := range in {
		d.Alloc(8)
		addr, buf := d.Alloc(n)
		r.In = append(r.In, buf)
		put(addr, n, true)
	}
	binary.LittleEndian.PutUint16(d.Mem[vq.avail+4+2*uint64(vq.sent%vq.n):], r.Head)
	vq.sent++
	binary.LittleEndian.PutUint16(d.Mem[vq.avail+2:], vq.sent)
	return r
}

// Kick tells the device of queue q's chains, and says whether the device
// interrupts for what it returned.
func (d *Driver) Kick(q int) bool { return d.write(regQueueNotify, uint32(q)) }

// Poll has the device do what it asked a CPU for, and says whether it
// interrupts.
func (d *Driver) Poll() bool { return d.bus.Poll() }

// word is the 32 bits of Mem at a multiple of 4, which the device reads
// and writes at once.
func (d *Driver) word(at uint64) *uint32 { return (*uint32)(unsafe.Pointer(&d.Mem[at])) }

// Used is the chains that the device returned on queue q since the last
// call, whose descriptors are free again. With EVENT_IDX it then asks for
// an interrupt at the next one, as the kernel's driver does once it has
// taken what there was, and takes what came before the device could see
// that.
func (d *Driver) Used(q int) []virtio.Used {
	vq := d.queues[q]
	var used []virtio.Used
	for {
		idx := uint16(atomic.LoadUint32(d.word(vq.used)) >> 16)
		if idx == vq.seen && d.Features&featureEventIdx != 0 {
			// used_event, after the ring; the half word beside it is
			// the driver's own room.
			atomic.StoreUint32(d.word(vq.avail+4+2*uint64(vq.n)), uint32(vq.seen))
			idx = uint16(atomic.LoadUint32(d.word(vq.used)) >> 16)
		}
		if idx == vq.seen {
			return used
		}
		used = d.take(vq, idx, used)
	}
}

// take adds the chains that the device returned up to idx to used.
func (d *Driver) take(vq *queue, idx uint16, used []virtio.Used) []virtio.Used {
	for ; vq.seen != idx; vq.seen++ {
		at := vq.used + 4 + 8*uint64(vq.seen%vq.n)
		u := virtio.Used{Head: uint16(binary.LittleEndian.Uint32(d.Mem[at:])), Len: binary.LittleEndian.Uint32(d.Mem[at+4:])}
		used = append(used, u)
		for i := u.Head; ; {
			vq.free = append(vq.free, i)
			desc := vq.desc + 16*uint64(i)
			if binary.LittleEndian.Uint16(d.Mem[desc+12:])&1 == 0 {
				break
			}
			i = binary.LittleEndian.Uint16(d.Mem[desc+14:])
		}
	}
	return used
}
