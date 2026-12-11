package vsock

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/adrianliechti/roomette/internal/virtio"
)

// The device's queues: what the host sends, what the guest sends, and
// events, of which the host has none.
const (
	queueRx = iota
	queueTx
	queueEvent
)

// The size of a packet's header, and the packet types and operations of
// virtio-vsock.
const (
	headerSize    = 44
	typeStream    = 1
	typeSeqpacket = 2

	opRequest       = 1
	opResponse      = 2
	opReset         = 3
	opShutdown      = 4
	opData          = 5
	opCreditUpdate  = 6
	opCreditRequest = 7

	// The flags of a shutdown: the sender receives no more, sends no more.
	shutdownReceive = 1
	shutdownSend    = 2

	// The flag of a sequenced packet's data that ends a message
	// (VIRTIO_VSOCK_SEQ_EOM).
	endOfMessage = 1

	// featureSeqpacket is VIRTIO_VSOCK_F_SEQPACKET: the device has
	// sequenced packets (SOCK_SEQPACKET) besides streams.
	featureSeqpacket = 1 << 1
)

// bufferSize is how much the guest may have sent that the host's reader
// has not taken: what the host tells the guest in every packet (buf_alloc).
// A stream's buffer grows to it only if the reader is that far behind.
const bufferSize = 1 << 20

// firstPort is where the ports begin that the host takes for the streams it
// dials and for Listen(0): above what a guest's program is likely to name.
const firstPort = 1 << 30

// A header is what every packet begins with.
type header struct {
	srcCID, dstCID   uint64
	srcPort, dstPort uint32
	length           uint32
	typ, op          uint16
	flags            uint32
	bufAlloc, fwdCnt uint32
}

func (h *header) decode(b []byte) {
	h.srcCID = binary.LittleEndian.Uint64(b)
	h.dstCID = binary.LittleEndian.Uint64(b[8:])
	h.srcPort = binary.LittleEndian.Uint32(b[16:])
	h.dstPort = binary.LittleEndian.Uint32(b[20:])
	h.length = binary.LittleEndian.Uint32(b[24:])
	h.typ = binary.LittleEndian.Uint16(b[28:])
	h.op = binary.LittleEndian.Uint16(b[30:])
	h.flags = binary.LittleEndian.Uint32(b[32:])
	h.bufAlloc = binary.LittleEndian.Uint32(b[36:])
	h.fwdCnt = binary.LittleEndian.Uint32(b[40:])
}

func (h *header) encode(b []byte) {
	binary.LittleEndian.PutUint64(b, h.srcCID)
	binary.LittleEndian.PutUint64(b[8:], h.dstCID)
	binary.LittleEndian.PutUint32(b[16:], h.srcPort)
	binary.LittleEndian.PutUint32(b[20:], h.dstPort)
	binary.LittleEndian.PutUint32(b[24:], h.length)
	binary.LittleEndian.PutUint16(b[28:], h.typ)
	binary.LittleEndian.PutUint16(b[30:], h.op)
	binary.LittleEndian.PutUint32(b[32:], h.flags)
	binary.LittleEndian.PutUint32(b[36:], h.bufAlloc)
	binary.LittleEndian.PutUint32(b[40:], h.fwdCnt)
}

// A key names a stream: the host's port and the guest's.
type key struct{ local, peer uint32 }

// A control is a packet without data that the host owes the guest. One for
// a stream says what the host has taken of the stream's data when it goes
// out, not when it was queued.
type control struct {
	h header
	c *Conn
}

// device is the virtio-vsock device.
//
// The guest's CPUs call it (Kick, Serve), several at a time, and so do the
// goroutines that use the streams. Only the first touch the queues. The
// packets of one stream keep their order in both directions because one
// CPU at a time fills the receive queue (rxmu) and one at a time empties
// the transmit queue (txmu). The locks nest in the order mu, Conn.mu, qmu,
// and no other way.
type device struct {
	mu sync.Mutex
	// +checklocks:mu
	conns map[key]*Conn
	// +checklocks:mu
	listeners map[uint32]*Listener
	// +checklocks:mu
	next uint32 // the port that the host takes next
	// +checklocks:mu
	up chan struct{} // closed while the guest's driver has the device
	// +checklocks:mu
	closed bool
	// wake has a CPU of the guest call Serve, while the driver has the
	// device; seqpacket says whether that driver takes sequenced packets.
	wake      atomic.Pointer[func()]
	seqpacket atomic.Bool

	// What the host has for the guest: packets without data, and the
	// streams whose writers wait. Each stream is in ready once.
	qmu sync.Mutex
	// +checklocks:qmu
	ctl []control
	// +checklocks:qmu
	ready []*Conn

	rxmu sync.Mutex
	// +checklocks:rxmu
	rx *virtio.Queue
	// +checklocks:rxmu
	in   virtio.Chain
	txmu sync.Mutex
	// +checklocks:txmu
	tx *virtio.Queue
	// +checklocks:txmu
	out virtio.Chain
}

func (d *device) init() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.conns = map[key]*Conn{}
	d.listeners = map[uint32]*Listener{}
	d.next = firstPort
	d.up = make(chan struct{})
}

func (d *device) ID() uint32       { return virtio.IDSocket }
func (d *device) Features() uint64 { return featureSeqpacket }

// Config is the guest's context ID, 64 bits wide.
func (d *device) Config() []byte { return binary.LittleEndian.AppendUint64(nil, Guest) }

// Queues: the guest's driver keeps a buffer of 4 KiB in each entry of the
// first, and sends packets of up to 64 KiB through the second.
func (d *device) Queues() []uint16 { return []uint16{128, 128, 16} }

func (d *device) Start(features uint64, queues []*virtio.Queue, wake func()) {
	d.seqpacket.Store(features&featureSeqpacket != 0)
	d.rxmu.Lock()
	d.rx = queues[queueRx]
	d.rxmu.Unlock()
	d.txmu.Lock()
	d.tx = queues[queueTx]
	d.txmu.Unlock()
	d.mu.Lock()
	d.wake.Store(&wake)
	close(d.up)
	d.mu.Unlock()
}

// Stop ends the streams: the guest that had them is gone, or its driver
// let go of the device.
func (d *device) Stop() {
	d.rxmu.Lock()
	d.rx = nil
	d.rxmu.Unlock()
	d.txmu.Lock()
	d.tx = nil
	d.txmu.Unlock()
	d.mu.Lock()
	conns := d.conns
	d.conns = map[key]*Conn{}
	if d.wake.Swap(nil) != nil {
		d.up = make(chan struct{})
	}
	// The streams that no Accept has returned yet stay with their
	// listeners: what the guest sent on them is as much there to read.
	var waiting []*Conn
	for _, l := range d.listeners {
		l.mu.Lock()
		waiting = append(waiting, l.queue...)
		l.mu.Unlock()
	}
	d.mu.Unlock()
	d.qmu.Lock()
	d.ctl, d.ready = nil, nil
	d.qmu.Unlock()
	// What the guest sent before it went is there to read.
	for _, c := range conns {
		c.end(io.EOF, syscall.ECONNRESET)
	}
	for _, c := range waiting {
		c.end(io.EOF, syscall.ECONNRESET)
	}
}

func (d *device) close() {
	d.mu.Lock()
	d.closed = true
	listeners := d.listeners
	d.listeners = map[uint32]*Listener{}
	conns := make([]*Conn, 0, len(d.conns))
	for _, c := range d.conns {
		conns = append(conns, c)
	}
	d.mu.Unlock()
	for _, l := range listeners {
		l.mu.Lock()
		l.closed = true
		l.cond.Broadcast()
		l.mu.Unlock()
	}
	for _, c := range conns {
		c.Close()
	}
}

// port takes a port of the host that nothing uses. The caller holds mu.
//
// +checklocks:d.mu
func (d *device) port() uint32 {
	for {
		p := d.next
		if d.next++; d.next == 0 || d.next == 1<<32-1 {
			d.next = firstPort
		}
		if _, taken := d.listeners[p]; !taken {
			return p
		}
	}
}

func (d *device) listen(port uint32, typ uint16) (*Listener, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	addr := &Addr{CID: Host, Port: port}
	switch {
	case d.closed:
		return nil, &net.OpError{Op: "listen", Net: "vsock", Addr: addr, Err: ErrDeviceClosed}
	case port == 1<<32-1:
		// VMADDR_PORT_ANY, which no stream has.
		return nil, &net.OpError{Op: "listen", Net: "vsock", Addr: addr, Err: syscall.EINVAL}
	case port == 0:
		port = d.port()
	case d.listeners[port] != nil:
		return nil, &net.OpError{Op: "listen", Net: "vsock", Addr: addr, Err: syscall.EADDRINUSE}
	}
	l := &Listener{d: d, port: port, typ: typ}
	l.cond.L = &l.mu
	d.listeners[port] = l
	return l, nil
}

func (d *device) unlisten(l *Listener) {
	d.mu.Lock()
	if d.listeners[l.port] == l {
		delete(d.listeners, l.port)
	}
	d.mu.Unlock()
	l.mu.Lock()
	waiting := l.queue
	l.queue, l.closed = nil, true
	l.cond.Broadcast()
	l.mu.Unlock()
	for _, c := range waiting {
		c.Close()
	}
}

func (d *device) dial(ctx context.Context, port uint32, typ uint16) (*Conn, error) {
	fail := func(err error) (*Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "vsock", Addr: &Addr{CID: Guest, Port: port}, Err: err}
	}
	for {
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			return fail(ErrDeviceClosed)
		}
		if d.wake.Load() == nil {
			up := d.up
			d.mu.Unlock()
			select {
			case <-up:
				continue
			case <-ctx.Done():
				return fail(ctx.Err())
			}
		}
		if typ == typeSeqpacket && !d.seqpacket.Load() {
			d.mu.Unlock()
			return fail(syscall.EPROTONOSUPPORT)
		}
		// The stream is new: nobody else has its lock.
		c, dialing := newConn(d, d.port(), port, typ), make(chan error, 1)
		c.mu.Lock()
		c.dialing = dialing
		c.mu.Unlock()
		d.conns[c.key()] = c
		d.mu.Unlock()
		d.send(control{h: header{op: opRequest}, c: c})
		select {
		case err := <-dialing:
			if err != nil {
				return fail(err)
			}
			return c, nil
		case <-ctx.Done():
			// The guest may have answered meanwhile: either way it hears
			// that there is no stream.
			if d.drop(c) {
				d.send(control{h: header{op: opReset}, c: c})
			}
			c.end(net.ErrClosed, net.ErrClosed)
			return fail(ctx.Err())
		}
	}
}

// drop forgets a stream, and says whether it was known.
func (d *device) drop(c *Conn) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.conns[c.key()] != c {
		return false
	}
	delete(d.conns, c.key())
	return true
}

// queue has a packet without data go to the guest with the next that go.
func (d *device) queue(p control) {
	d.qmu.Lock()
	d.ctl = append(d.ctl, p)
	d.qmu.Unlock()
}

// send queues a packet without data for the guest and has a CPU of the
// guest put it into the queue. It may be called with a stream's lock held.
func (d *device) send(p control) {
	d.queue(p)
	d.kick()
}

// enqueue has a stream with data for the guest wait for its turn, once.
// The caller holds the stream's lock.
func (d *device) enqueue(c *Conn) {
	d.qmu.Lock()
	if !c.queued {
		c.queued = true
		d.ready = append(d.ready, c)
	}
	d.qmu.Unlock()
}

// write queues a stream whose writer waits. The caller holds the stream's
// lock.
func (d *device) write(c *Conn) {
	d.enqueue(c)
	d.kick()
}

func (d *device) kick() {
	if wake := d.wake.Load(); wake != nil {
		(*wake)()
	}
}

// Kick: the guest's driver added buffers to a queue.
func (d *device) Kick(i int) {
	switch i {
	case queueRx:
		d.pump()
	case queueTx:
		d.receive()
		d.pump()
	}
}

// Serve: a goroutine of the host has something for the guest.
func (d *device) Serve() { d.pump() }

// receive takes the packets that the guest sent.
func (d *device) receive() {
	d.txmu.Lock()
	defer d.txmu.Unlock()
	if d.tx == nil {
		return
	}
	taken := false
	for d.tx.Pop(&d.out) {
		d.packet(d.out.Out)
		d.tx.Push(d.out.Head, 0)
		taken = true
	}
	if taken {
		d.tx.Interrupt()
	}
}

// reply answers a packet that belongs to no stream with a reset.
func (d *device) reply(h *header) {
	if h.op == opReset {
		return
	}
	d.qmu.Lock()
	// A guest that sends faster than it receives gets no more answers
	// than it has room for in its queue many times over.
	if len(d.ctl) < 4096 {
		d.ctl = append(d.ctl, control{h: header{srcCID: h.dstCID, dstCID: h.srcCID, srcPort: h.dstPort, dstPort: h.srcPort, typ: h.typ, op: opReset}})
	}
	d.qmu.Unlock()
}

// packet is one packet of the guest: its header and its data, in the
// buffers of a chain.
func (d *device) packet(bufs [][]byte) {
	var raw [headerSize]byte
	if virtio.Size(bufs) < headerSize {
		return
	}
	virtio.Read(raw[:], bufs)
	bufs = virtio.Skip(bufs, len(raw))
	var h header
	h.decode(raw[:])
	if uint64(h.length) > uint64(virtio.Size(bufs)) {
		return
	}
	if h.dstCID != Host || h.typ != typeStream && h.typ != typeSeqpacket {
		// Another machine, or a datagram: there are none.
		d.reply(&h)
		return
	}
	d.mu.Lock()
	c := d.conns[key{local: h.dstPort, peer: h.srcPort}]
	if c != nil && c.typ != h.typ {
		// A stream's packets are of its type: the packet is answered with a
		// reset, and the stream goes on, as in the guest's kernel.
		d.mu.Unlock()
		d.reply(&h)
		return
	}
	if c == nil {
		l := d.listeners[h.dstPort]
		if h.op != opRequest || l == nil || l.typ != h.typ {
			d.mu.Unlock()
			d.reply(&h)
			return
		}
		l.mu.Lock()
		if l.closed || len(l.queue) >= backlog {
			l.mu.Unlock()
			d.mu.Unlock()
			d.reply(&h)
			return
		}
		// The stream is new: nobody else has its lock.
		c = newConn(d, h.dstPort, h.srcPort, h.typ)
		c.mu.Lock()
		c.peerAlloc, c.peerFwd = h.bufAlloc, h.fwdCnt
		c.mu.Unlock()
		d.conns[c.key()] = c
		l.queue = append(l.queue, c)
		l.cond.Signal()
		l.mu.Unlock()
		d.mu.Unlock()
		d.queue(control{h: header{op: opResponse}, c: c})
		return
	}
	// The stream's end may take it out of the table, which mu is held for.
	gone := c.packet(&h, bufs)
	if gone {
		delete(d.conns, c.key())
	}
	d.mu.Unlock()
}

// pump fills the guest's receive buffers with what the host has for it:
// the packets without data first, then the data of the streams in turn, a
// buffer each.
func (d *device) pump() {
	d.rxmu.Lock()
	defer d.rxmu.Unlock()
	if d.rx == nil {
		return
	}
	filled := false
	for {
		d.qmu.Lock()
		work := len(d.ctl) > 0 || len(d.ready) > 0
		d.qmu.Unlock()
		if !work || !d.rx.Pop(&d.in) {
			break
		}
		room := virtio.Size(d.in.In)
		if room < headerSize {
			d.rx.Push(d.in.Head, 0)
			continue
		}
		var raw [headerSize]byte
		d.qmu.Lock()
		if len(d.ctl) > 0 {
			p := d.ctl[0]
			d.ctl[0] = control{}
			d.ctl = d.ctl[1:]
			d.qmu.Unlock()
			if p.c != nil {
				p.c.stamp(&p.h)
			}
			p.h.encode(raw[:])
			put(d.in.In, raw[:], nil)
			d.rx.Push(d.in.Head, headerSize)
			filled = true
			continue
		}
		c := d.ready[0]
		d.ready = d.ready[1:]
		c.queued = false
		d.qmu.Unlock()
		n := c.fill(d.in.In, room-headerSize)
		if n < 0 {
			// Nothing to send after all, or no room at the guest's end.
			d.rx.Undo()
			continue
		}
		d.rx.Push(d.in.Head, uint32(headerSize+n))
		filled = true
	}
	if filled {
		d.rx.Interrupt()
	}
}

// put writes a header and data to the buffers of a chain, which have room
// for both.
func put(bufs [][]byte, head, data []byte) {
	virtio.Write(virtio.Skip(bufs, virtio.Write(bufs, head)), data)
}
