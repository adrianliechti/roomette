package virtio

import (
	"encoding/binary"
	"sync"
	"sync/atomic"
	"unsafe"
)

// A descriptor's flags.
const (
	descNext     = 1 << 0
	descWrite    = 1 << 1
	descIndirect = 1 << 2
)

// availNoInterrupt is the flag of the available ring with which the driver
// asks not to be interrupted: it looks at the used ring anyway. With
// VIRTIO_RING_F_EVENT_IDX the driver says instead when to interrupt it.
const availNoInterrupt = 1

// A Queue is a split virtqueue: the driver's table of descriptors, its ring
// of the chains that it made available, and the device's ring of those that
// it returned, all three in the guest's memory.
type Queue struct {
	slot *slot
	// mu is for the device's place in the two rings, which the guest's
	// CPUs move at the same time.
	mu sync.Mutex
	// +checklocks:mu
	mem []byte
	// +checklocks:mu
	num uint32
	// +checklocks:mu
	desc uint64
	// +checklocks:mu
	avail uint64
	// +checklocks:mu
	used uint64
	// +checklocks:mu
	next uint16 // of the available ring: the chain to take next
	// +checklocks:mu
	idx uint16 // of the used ring: how many the device returned
	// With VIRTIO_RING_F_EVENT_IDX (event) the two sides tell each other
	// at which index of its ring to be told: the driver after which used
	// chain to interrupt it (used_event, after the available ring), the
	// device at which available chain to notify it (avail_event, after
	// the used ring). signalled is the used ring's index when the device
	// last decided whether to interrupt; asked is the avail_event that it
	// last wrote, if armed.
	// +checklocks:mu
	event bool
	// +checklocks:mu
	signalled uint16
	// +checklocks:mu
	asked uint16
	// +checklocks:mu
	armed bool
}

// A Chain is one request of the driver: buffers that it filled for the
// device and buffers that the device fills for it, as slices of the guest's
// memory. Neighbours in memory are one slice.
type Chain struct {
	Head uint16
	Out  [][]byte // what the driver wrote
	In   [][]byte // where the device answers
}

func (q *Queue) set(mem []byte, num uint32, desc, avail, used uint64, event bool) {
	q.mu.Lock()
	q.mem, q.num, q.desc, q.avail, q.used = mem, num, desc, avail, used
	q.next, q.idx = 0, 0
	q.event, q.signalled, q.armed = event, 0, false
	q.mu.Unlock()
}

// Ready says whether the driver set the queue up.
func (q *Queue) Ready() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.num != 0
}

// word is the 32 bits at an address of the guest's memory that is a
// multiple of four, for the accesses that the guest's CPUs see as a whole.
func word(mem []byte, at uint64) *uint32 { return (*uint32)(unsafe.Pointer(&mem[at : at+4][0])) }

// load16 reads the 16 bits at an even address as a whole: in the word that
// has them.
func load16(mem []byte, at uint64) uint16 {
	return uint16(atomic.LoadUint32(word(mem, at&^3)) >> (8 * (at & 2)))
}

// store16 writes 16 bits at an even address as a whole, and leaves the
// other half of their word as it is.
func store16(mem []byte, at uint64, v uint16) {
	w, shift := word(mem, at&^3), 8*(at&2)
	for {
		old := atomic.LoadUint32(w)
		if atomic.CompareAndSwapUint32(w, old, old&^(0xffff<<shift)|uint32(v)<<shift) {
			return
		}
	}
}

// availIndex is the available ring's index: how many chains the driver
// made available. The ring's flags and its index are one word.
//
// +checklocks:q.mu
func (q *Queue) availIndex() uint16 { return uint16(atomic.LoadUint32(word(q.mem, q.avail)) >> 16) }

// Pop takes the next chain that the driver made available into c, whose
// slices it reuses, and says whether there was one. A chain that is not
// what the driver may send goes back to it unanswered.
func (q *Queue) Pop(c *Chain) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.num != 0 {
		if q.availIndex() == q.next {
			if !q.event {
				return false
			}
			// The driver notifies the device of the next chain that it
			// makes available, and of none before that: the device takes
			// them all until there is none. It looks once more for one
			// that the driver made available before it saw this.
			if !q.armed || q.asked != q.next {
				store16(q.mem, q.used+4+8*uint64(q.num), q.next)
				q.asked, q.armed = q.next, true
			}
			if q.availIndex() == q.next {
				return false
			}
			continue
		}
		head := binary.LittleEndian.Uint16(q.mem[q.avail+4+2*uint64(uint32(q.next)%q.num):])
		q.next++
		if q.walk(head, c) {
			return true
		}
		q.push(Used{Head: head})
	}
	return false
}

// maxIndirect is the most descriptors of an indirect table, as in QEMU.
// The drivers' chains are no longer than their queues, of 256 descriptors
// at most here.
const maxIndirect = 1024

// walk collects the buffers of the chain that begins at descriptor head.
//
// +checklocks:q.mu
func (q *Queue) walk(head uint16, c *Chain) bool {
	c.Head, c.Out, c.In = head, c.Out[:0], c.In[:0]
	table, count := q.mem[q.desc:q.desc+16*uint64(q.num)], q.num
	size := uint64(len(q.mem))
	indirect := false
	var outEnd, inEnd, total uint64
	// A chain has no more descriptors than its table.
	for i, left := uint32(head), count; ; left-- {
		if left == 0 || i >= count {
			return false
		}
		d := table[16*i : 16*i+16]
		addr, length := binary.LittleEndian.Uint64(d), uint64(binary.LittleEndian.Uint32(d[8:]))
		flags, next := binary.LittleEndian.Uint16(d[12:]), binary.LittleEndian.Uint16(d[14:])
		if length > size || addr > size-length {
			return false
		}
		if flags&descIndirect != 0 {
			// A table of its own for the rest of the chain, which the
			// driver uses once and for one chain.
			if indirect || flags&descNext != 0 || length == 0 || length%16 != 0 || length > 16*maxIndirect {
				return false
			}
			indirect, table, count = true, q.mem[addr:addr+length], uint32(length/16)
			i, left = 0, count+1
			continue
		}
		if length != 0 {
			// The buffers of a chain are apart: more bytes than the
			// memory has would be the same ones again.
			if total += length; total > size {
				return false
			}
			if flags&descWrite != 0 {
				c.In = join(q.mem, c.In, &inEnd, addr, length)
			} else if len(c.In) != 0 {
				// What the device reads comes first.
				return false
			} else {
				c.Out = join(q.mem, c.Out, &outEnd, addr, length)
			}
		}
		if flags&descNext == 0 {
			return true
		}
		i = uint32(next)
	}
}

// join adds the n bytes of the guest's memory at addr to list, as part of
// the last slice where they follow that in memory: the pages of one request
// often do. end is where the last slice ends.
func join(mem []byte, list [][]byte, end *uint64, addr, n uint64) [][]byte {
	if last := len(list) - 1; last >= 0 && *end == addr {
		start := addr - uint64(len(list[last]))
		list[last] = mem[start : addr+n : addr+n]
	} else {
		list = append(list, mem[addr:addr+n:addr+n])
	}
	*end = addr + n
	return list
}

// Push returns the chain that began at head to the driver, with n bytes
// written to its buffers.
func (q *Queue) Push(head uint16, n uint32) {
	q.mu.Lock()
	if q.num != 0 {
		q.push(Used{Head: head, Len: n})
	}
	q.mu.Unlock()
}

// push returns chains to the driver, which finds them all at once: the
// ring's flags, which the device leaves at zero, and its index are one word,
// stored after the entries.
//
// +checklocks:q.mu
func (q *Queue) push(used ...Used) {
	for i, u := range used {
		at := q.used + 4 + 8*uint64(uint32(q.idx+uint16(i))%q.num)
		binary.LittleEndian.PutUint32(q.mem[at:], uint32(u.Head))
		binary.LittleEndian.PutUint32(q.mem[at+4:], u.Len)
	}
	q.idx += uint16(len(used))
	atomic.StoreUint32(word(q.mem, q.used), uint32(q.idx)<<16)
}

// Used is a chain to return to the driver, with how much was written to
// its buffers.
type Used struct {
	Head uint16
	Len  uint32
}

// PushAll returns chains to the driver at once: it finds all of them or
// none, as it must the buffers of one packet.
func (q *Queue) PushAll(used []Used) {
	q.mu.Lock()
	if q.num != 0 && len(used) != 0 {
		q.push(used...)
	}
	q.mu.Unlock()
}

// Interrupt has the driver told that the device returned chains, unless
// the driver asked not to be told: it is then looking at the ring already,
// and looks once more after it asks to be told again. The CPU that the
// device works on gets the interrupt once the device is done (Bus.Notify).
func (q *Queue) Interrupt() {
	q.mu.Lock()
	quiet := q.num == 0
	switch {
	case quiet:
	case q.event:
		// Whether the used chains since the last decision passed the one
		// after which the driver asked to be interrupted.
		after := load16(q.mem, q.avail+4+2*uint64(q.num))
		quiet = q.idx-after-1 >= q.idx-q.signalled
		q.signalled = q.idx
	default:
		quiet = atomic.LoadUint32(word(q.mem, q.avail))&availNoInterrupt != 0
	}
	q.mu.Unlock()
	if quiet {
		return
	}
	q.slot.pending.Or(interruptRing)
	q.slot.irq.Store(true)
}

// Size sums the lengths of a chain's buffers.
func Size(bufs [][]byte) int {
	n := 0
	for _, b := range bufs {
		n += len(b)
	}
	return n
}

// Read copies the start of a chain's buffers to p, as much as there is of
// either, and returns how many bytes.
func Read(p []byte, bufs [][]byte) int {
	n := 0
	for _, b := range bufs {
		if n += copy(p[n:], b); n == len(p) {
			break
		}
	}
	return n
}

// Write copies p to the start of a chain's buffers, as much as there is of
// either, and returns how many bytes.
func Write(bufs [][]byte, p []byte) int {
	n := 0
	for _, b := range bufs {
		if n += copy(b, p[n:]); n == len(p) {
			break
		}
	}
	return n
}

// Skip is a chain's buffers after their first n bytes. It changes bufs: the
// buffer that the n bytes end in starts after them.
func Skip(bufs [][]byte, n int) [][]byte {
	for len(bufs) > 0 && n >= len(bufs[0]) {
		n -= len(bufs[0])
		bufs = bufs[1:]
	}
	if n > 0 && len(bufs) > 0 {
		bufs[0] = bufs[0][n:]
	}
	return bufs
}

// Undo puts the chain that Pop took last back, to be the next that it
// takes: the device has no use for it yet. Nothing may have taken or
// returned a chain since.
func (q *Queue) Undo() { q.Rewind(1) }

// Rewind puts the last n chains that Pop took back, to be taken again in
// their order. Nothing may have taken or returned a chain since the first
// of them was taken.
func (q *Queue) Rewind(n int) {
	q.mu.Lock()
	if q.num != 0 {
		q.next -= uint16(n)
	}
	q.mu.Unlock()
}
