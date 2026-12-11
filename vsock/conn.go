package vsock

import (
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
)

// A Conn is a stream between a program of the host and one of the guest.
// It is a net.Conn, and its two directions end separately (CloseRead,
// CloseWrite), as a TCP connection's do.
//
// Write returns once the guest's kernel has the bytes, so a guest that does
// not read holds the writer back; and the guest's writer waits likewise
// while the host is a megabyte behind with reading.
//
// A Conn of ListenSeqpacket or DialSeqpacket keeps the bounds of messages.
// Each Write is one message, which fails with EMSGSIZE where it is larger
// than the guest's socket has room for: 256 KiB unless its program asked
// for more (SO_VM_SOCKETS_BUFFER_SIZE). Each Read takes one message; what
// of it does not fit in its buffer is dropped, as recv does without
// MSG_TRUNC.
type Conn struct {
	d     *device
	local uint32 // the host's port
	peer  uint32 // the guest's
	typ   uint16 // typeStream or typeSeqpacket

	wmu sync.Mutex // one Write at a time

	mu   sync.Mutex
	cond sync.Cond
	// +checklocks:mu
	dialing chan error // what Dial waits for
	// +checklocks:mu
	open bool // the guest answered the host's request

	// What the guest sent: the bytes that wait for Read, how many Read
	// took in all (fwd_cnt), and how many of those the guest knows of.
	// +checklocks:mu
	buf ring
	// +checklocks:mu
	fwd uint32
	// +checklocks:mu
	told uint32
	// +checklocks:mu
	crediting bool // a credit update is on its way
	// +checklocks:mu
	rerr error // what Read returns once buf is empty
	// The lengths of the whole messages in buf, of a sequenced stream, and
	// how much of the next one came.
	// +checklocks:mu
	msgs []int
	// +checklocks:mu
	partial int

	// What the host sends: the bytes of the Write that waits, how many
	// went, and the room at the guest's end as its last packet had it.
	// +checklocks:mu
	wbuf []byte
	// +checklocks:mu
	wdone int
	// +checklocks:mu
	sent uint32 // tx_cnt
	// +checklocks:mu
	peerAlloc uint32
	// +checklocks:mu
	peerFwd uint32
	// +checklocks:mu
	asked bool // the host asked how much room there is
	// +checklocks:mu
	werr   error // what Write returns
	queued bool  // among the device's ready streams (device.qmu)

	// +checklocks:mu
	closed bool // Close was called
	// +checklocks:mu
	gone bool // the device no longer knows the stream
	// +checklocks:mu
	shut uint32 // the directions that the host ended
	// +checklocks:mu
	peerShut uint32 // the directions that the guest ended

	// +checklocks:mu
	rdeadline deadline
	// +checklocks:mu
	wdeadline deadline
}

func newConn(d *device, local, peer uint32, typ uint16) *Conn {
	c := &Conn{d: d, local: local, peer: peer, typ: typ}
	c.cond.L = &c.mu
	return c
}

func (c *Conn) key() key { return key{local: c.local, peer: c.peer} }

// LocalAddr is the host's end.
func (c *Conn) LocalAddr() net.Addr { return &Addr{CID: Host, Port: c.local} }

// RemoteAddr is the guest's end.
func (c *Conn) RemoteAddr() net.Addr { return &Addr{CID: Guest, Port: c.peer} }

func (c *Conn) fail(op string, err error) error {
	if err == io.EOF {
		return err
	}
	return &net.OpError{Op: op, Net: "vsock", Source: c.LocalAddr(), Addr: c.RemoteAddr(), Err: err}
}

// Read takes what the guest sent. It returns io.EOF once the guest ended
// its direction of the stream, or the stream, or itself.
func (c *Conn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if n, taken := c.take(p); taken > 0 {
			c.fwd += uint32(taken)
			// The guest hears of the room in every packet that the host
			// sends it, and in one of its own once it could be short.
			if !c.crediting && !c.gone && c.fwd-c.told >= bufferSize/4 {
				c.crediting = true
				c.d.send(control{h: header{op: opCreditUpdate}, c: c})
			}
			return n, nil
		}
		switch {
		case c.rerr != nil:
			return 0, c.fail("read", c.rerr)
		case len(p) == 0:
			return 0, nil
		case c.rdeadline.expired():
			return 0, c.fail("read", os.ErrDeadlineExceeded)
		}
		c.cond.Wait()
	}
}

// take reads what the guest sent into p: of a stream as much as there is,
// of a sequenced stream the next message, of which it drops what p has no
// room for. It returns how much it read and how much it took of the
// buffer, which is 0 where there is nothing to read yet.
//
// +checklocks:c.mu
func (c *Conn) take(p []byte) (n, taken int) {
	if c.typ != typeSeqpacket {
		n = c.buf.read(p)
		return n, n
	}
	if len(c.msgs) == 0 {
		return 0, 0
	}
	m := c.msgs[0]
	c.msgs = c.msgs[1:]
	n = c.buf.read(p[:min(len(p), m)])
	c.buf.discard(m - n)
	return n, m
}

// Write sends p to the guest, and returns once the guest's kernel has it.
func (c *Conn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.werr != nil {
		return 0, c.fail("write", c.werr)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if c.typ == typeSeqpacket && uint64(len(p)) > uint64(c.peerAlloc) {
		// The guest's program reads whole messages: one that its socket
		// has no room for would wait for room forever.
		return 0, c.fail("write", syscall.EMSGSIZE)
	}
	c.wbuf, c.wdone = p, 0
	c.d.write(c)
	for c.wbuf != nil && c.werr == nil && !c.wdeadline.expired() {
		c.cond.Wait()
	}
	n := c.wdone
	if c.wbuf == nil {
		return n, nil
	}
	// The CPU that copies the bytes holds the lock while it does: it has
	// none of them after this.
	c.wbuf = nil
	if c.werr != nil {
		return n, c.fail("write", c.werr)
	}
	return n, c.fail("write", os.ErrDeadlineExceeded)
}

// fill writes a packet of the stream's data, of at most room bytes, to the
// buffers of a chain of the guest, and returns how many bytes of data that
// was; -1 if the stream has none to send or the guest no room for any. A
// CPU of the guest calls it, one at a time.
func (c *Conn) fill(in [][]byte, room int) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.wbuf == nil || c.werr != nil {
		return -1
	}
	var credit uint32
	if used := c.sent - c.peerFwd; used < c.peerAlloc {
		credit = c.peerAlloc - used
	}
	n := min(len(c.wbuf)-c.wdone, room, int(min(credit, 1<<30)))
	if n <= 0 {
		// The guest says how much room it has when its reader made some.
		// Asking once is for a guest that does not.
		if !c.asked {
			c.asked = true
			c.d.queue(control{h: header{op: opCreditRequest}, c: c})
		}
		return -1
	}
	c.asked = false
	h := header{op: opData, length: uint32(n)}
	if c.typ == typeSeqpacket && c.wdone+n == len(c.wbuf) {
		h.flags = endOfMessage
	}
	c.address(&h)
	var raw [headerSize]byte
	h.encode(raw[:])
	put(in, raw[:], c.wbuf[c.wdone:c.wdone+n])
	c.sent += uint32(n)
	if c.wdone += n; c.wdone == len(c.wbuf) {
		c.wbuf = nil
		c.cond.Broadcast()
	} else {
		// The other streams have their turn before the rest goes.
		c.d.enqueue(c)
	}
	return n
}

// address fills in what every packet of the stream has: its ends, and how
// much the host's reader took, which the guest then knows. The caller
// holds the lock.
//
// +checklocks:c.mu
func (c *Conn) address(h *header) {
	h.srcCID, h.dstCID = Host, Guest
	h.srcPort, h.dstPort = c.local, c.peer
	h.typ = c.typ
	h.bufAlloc, h.fwdCnt = bufferSize, c.fwd
	c.told = c.fwd
	if h.op == opCreditUpdate {
		c.crediting = false
	}
}

// stamp is address for a packet without data, where it goes out.
func (c *Conn) stamp(h *header) {
	c.mu.Lock()
	c.address(h)
	c.mu.Unlock()
}

// packet is a packet of the guest for the stream. It says whether the
// stream is over, for the device to forget it. The device calls it for one
// packet at a time, with its table locked.
func (c *Conn) packet(h *header, bufs [][]byte) (gone bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.peerAlloc, c.peerFwd = h.bufAlloc, h.fwdCnt
	if c.wbuf != nil {
		// A writer that waited for room has its turn again.
		c.d.enqueue(c)
	}
	switch h.op {
	case opResponse:
		if c.dialing == nil || c.open {
			return c.reset()
		}
		c.open = true
		c.dialing <- nil
	case opData:
		if c.dialing != nil && !c.open {
			return c.reset()
		}
		if c.rerr != nil {
			// The host's reader is gone, as the guest knows or will.
			break
		}
		if uint64(h.length) > uint64(bufferSize-c.buf.n) {
			// More than the guest was told there is room for.
			return c.reset()
		}
		c.buf.write(bufs, int(h.length))
		if c.typ == typeSeqpacket {
			if c.partial += int(h.length); h.flags&endOfMessage != 0 {
				c.msgs = append(c.msgs, c.partial)
				c.partial = 0
			}
		}
		c.cond.Broadcast()
	case opCreditUpdate:
	case opCreditRequest:
		c.d.queue(control{h: header{op: opCreditUpdate}, c: c})
	case opShutdown:
		c.peerShut |= h.flags & (shutdownReceive | shutdownSend)
		if h.flags&shutdownSend != 0 && c.rerr == nil {
			c.rerr = io.EOF
		}
		if h.flags&shutdownReceive != 0 && c.werr == nil {
			c.werr = syscall.EPIPE
		}
		c.cond.Broadcast()
		if c.peerShut == shutdownReceive|shutdownSend {
			// The guest closed the stream and waits to hear that the host
			// knows.
			c.d.queue(control{h: header{op: opReset}, c: c})
			c.gone = true
			return true
		}
	case opReset:
		if c.dialing != nil && !c.open {
			// Nothing listens at the port.
			c.finish(syscall.ECONNREFUSED, syscall.ECONNREFUSED)
		} else {
			c.finish(syscall.ECONNRESET, syscall.ECONNRESET)
		}
		return true
	default:
		return c.reset()
	}
	return false
}

// reset ends a stream whose guest broke the protocol: it hears a reset,
// and the host's Read and Write that the connection was reset.
//
// +checklocks:c.mu
func (c *Conn) reset() bool {
	c.d.queue(control{h: header{op: opReset}, c: c})
	c.finish(syscall.ECONNRESET, syscall.ECONNRESET)
	return true
}

// finish is the end of the stream by the guest or the device: what Read
// returns after the bytes that are there, and Write at once, unless they
// had an end already. The caller holds the lock.
//
// +checklocks:c.mu
func (c *Conn) finish(rerr, werr error) {
	c.gone = true
	if c.rerr == nil {
		c.rerr = rerr
	}
	if c.werr == nil {
		c.werr = werr
	}
	if c.dialing != nil && !c.open {
		select {
		case c.dialing <- werr:
		default:
		}
	}
	c.cond.Broadcast()
}

func (c *Conn) end(rerr, werr error) {
	c.mu.Lock()
	c.finish(rerr, werr)
	c.mu.Unlock()
}

// Close ends the stream in both directions. What the guest sent and Read
// did not take is dropped; what Write returned for reaches the guest's
// program before it sees the end.
func (c *Conn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.rerr, c.werr = net.ErrClosed, net.ErrClosed
	c.buf, c.msgs, c.partial = ring{}, nil, 0
	c.cond.Broadcast()
	c.mu.Unlock()
	// The guest answers with a reset, which then is for a stream that the
	// device no longer has, as is whatever else the guest still sends.
	if c.d.drop(c) {
		c.end(net.ErrClosed, net.ErrClosed)
		c.d.send(control{h: header{op: opShutdown, flags: shutdownReceive | shutdownSend}, c: c})
	}
	return nil
}

// CloseWrite ends the host's direction: the guest's program reads the end
// of the stream after what was written, and may go on writing.
func (c *Conn) CloseWrite() error { return c.shutdown(shutdownSend) }

// CloseRead ends the guest's direction: its program can write no more.
func (c *Conn) CloseRead() error { return c.shutdown(shutdownReceive) }

func (c *Conn) shutdown(flags uint32) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return c.fail("close", net.ErrClosed)
	}
	if flags&shutdownSend != 0 && c.werr == nil {
		c.werr = syscall.EPIPE
	}
	if flags&shutdownReceive != 0 && c.rerr == nil {
		c.rerr = io.EOF
		c.buf, c.msgs, c.partial = ring{}, nil, 0
	}
	c.cond.Broadcast()
	if flags &^= c.shut; flags != 0 && !c.gone {
		c.shut |= flags
		c.d.send(control{h: header{op: opShutdown, flags: flags}, c: c})
	}
	return nil
}

// A deadline is a time after which Read or Write gives up.
type deadline struct {
	t     time.Time
	timer *time.Timer
}

func (d *deadline) expired() bool { return !d.t.IsZero() && !time.Now().Before(d.t) }

func (c *Conn) setDeadline(d *deadline, t time.Time) {
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	if d.t = t; !t.IsZero() {
		d.timer = time.AfterFunc(time.Until(t), func() {
			c.mu.Lock()
			c.cond.Broadcast()
			c.mu.Unlock()
		})
	}
	c.cond.Broadcast()
}

// SetDeadline sets both deadlines. The zero time is none.
func (c *Conn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setDeadline(&c.rdeadline, t)
	c.setDeadline(&c.wdeadline, t)
	return nil
}

// SetReadDeadline has Read give up at t, the Read that waits included.
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setDeadline(&c.rdeadline, t)
	return nil
}

// SetWriteDeadline has Write give up at t, the Write that waits included.
func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setDeadline(&c.wdeadline, t)
	return nil
}

// A ring holds the bytes that the guest sent and the host did not read
// yet. It grows with them, to bufferSize at most.
type ring struct {
	b    []byte
	r, n int // where the first byte is, and how many there are
}

// write adds the first n bytes of bufs.
func (q *ring) write(bufs [][]byte, n int) {
	if need := q.n + n; need > len(q.b) {
		size := max(len(q.b), 16<<10)
		for size < need {
			size *= 2
		}
		b := make([]byte, size)
		k := copy(b, q.b[q.r:min(q.r+q.n, len(q.b))])
		copy(b[k:q.n], q.b)
		q.b, q.r = b, 0
	}
	for _, src := range bufs {
		if len(src) > n {
			src = src[:n]
		}
		n -= len(src)
		for len(src) > 0 {
			w := (q.r + q.n) % len(q.b)
			k := copy(q.b[w:min(len(q.b), w+len(q.b)-q.n)], src)
			src = src[k:]
			q.n += k
		}
		if n == 0 {
			break
		}
	}
}

// discard drops the first n bytes, of which there are as many.
func (q *ring) discard(n int) {
	if n == 0 {
		return
	}
	q.r = (q.r + n) % len(q.b)
	if q.n -= n; q.n == 0 {
		q.r = 0
	}
}

// read takes up to len(p) bytes.
func (q *ring) read(p []byte) int {
	total := 0
	for len(p) > 0 && q.n > 0 {
		k := copy(p, q.b[q.r:min(q.r+q.n, len(q.b))])
		p = p[k:]
		q.n -= k
		total += k
		if q.r += k; q.r == len(q.b) || q.n == 0 {
			q.r = 0
		}
	}
	return total
}
