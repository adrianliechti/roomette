// Package virtiotest is a driver's side of a virtio device, for the tests
// of the host's devices: it sets a device up as the kernel's driver does,
// with queues in a memory of its own, sends it requests and takes what the
// device returns.
package virtiotest

import (
	"encoding/binary"
	"testing"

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

// Used is a chain that the device returned, and how much it wrote.
type Used struct {
	Head uint16
	Len  uint32
}

// New sets dev up with a memory of size bytes and the features that it
// offers, less those of without.
func New(t testing.TB, dev virtio.Device, size int, without uint64) *Driver {
	t.Helper()
	d := &Driver{Mem: make([]byte, size), Woken: make(chan struct{}, 1), t: t, next: 4096}
	d.bus = virtio.NewBus(d.Mem, []virtio.Device{dev}, func(int) {
		select {
		case d.Woken <- struct{}{}:
		default:
		}
	})
	t.Cleanup(d.bus.Close)
	if id := d.bus.Init(0); id < 0 || uint32(id)&^virtio.AnyCPU != dev.ID() {
		t.Fatalf("the bus has device %d", id)
	}
	d.Features = d.bus.Features(0) &^ without
	if e := d.bus.SetFeatures(0, d.Features); e != 0 {
		t.Fatalf("the device refused its own features: %d", e)
	}
	for i := uint64(0); ; i++ {
		n := d.bus.QueueMax(0, i)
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
		if e := d.bus.QueueSet(0, i, uint64(n), q.desc, q.avail, q.used); e != 0 {
			t.Fatalf("queue %d: %d", i, e)
		}
		d.queues = append(d.queues, q)
	}
	d.bus.Status(0, 1|2|4|8) // acknowledged, with a driver that is set up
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

// Config reads n bytes of the device's configuration at offset.
func (d *Driver) Config(offset, n int) []byte {
	at, buf := d.Alloc(n)
	d.bus.Config(0, uint64(offset), at, uint64(n), 0)
	return buf
}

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
func (d *Driver) Kick(q int) bool { return d.bus.Notify(0, 0, uint64(q)) }

// Poll has the device do what it asked a CPU for, and says whether it
// interrupts.
func (d *Driver) Poll() bool { return d.bus.Poll() }

// Used is the chains that the device returned on queue q since the last
// call, whose descriptors are free again.
func (d *Driver) Used(q int) []Used {
	vq := d.queues[q]
	var used []Used
	for idx := binary.LittleEndian.Uint16(d.Mem[vq.used+2:]); vq.seen != idx; vq.seen++ {
		at := vq.used + 4 + 8*uint64(vq.seen%vq.n)
		u := Used{Head: uint16(binary.LittleEndian.Uint32(d.Mem[at:])), Len: binary.LittleEndian.Uint32(d.Mem[at+4:])}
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
