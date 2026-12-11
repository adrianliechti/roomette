// Package vsock is the host's side of a guest's AF_VSOCK sockets: streams
// between a program of the guest and the Go program that runs the guest,
// with no network between them. Nothing has an address to configure, no
// packet is routed or filtered, and a stream is there before the guest has
// its network up and whether it has one or not.
//
// A guest's program connects to the host, which is context ID 2, at a port
// that the host listens on:
//
//	sockets := vsock.New()
//	ln, err := sockets.Listen(1024)
//	go roomette.Run(ctx, roomette.Config{Sockets: sockets, ...})
//	conn, err := ln.Accept()
//
// and the host connects to a port that a program of the guest listens on:
//
//	conn, err := sockets.Dial(ctx, 22)
//
// In the guest these are sockets of the family AF_VSOCK and the type
// SOCK_STREAM, as socat (VSOCK-CONNECT:2:1024, VSOCK-LISTEN:22), ncat
// (--vsock), systemd's socket units and OpenSSH's sshd under systemd use
// them. Roomette's own kwbox, which every guest has in its initramfs, opens
// them for the programs that do not: see the README.
//
// ListenSeqpacket and DialSeqpacket are for sockets of the type
// SOCK_SEQPACKET, which keep the bounds of messages: each Write of the
// host is one message, which the guest's program reads with one recv, and
// each Read takes one message that the guest's program sent with one send.
// A port is a stream's or a sequenced one's, as in the guest's kernel.
//
// The device is the standard one, virtio-vsock, which Linux has a driver
// for: in the guest's kernel a stream goes through stock drivers alone,
// virtio-vsock's on virtio-mmio's.
package vsock

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/adrianliechti/roomette/internal/virtio"
)

// The context IDs. A guest's program connects to Host; a stream's other end
// is Guest, whichever guest the device belongs to.
const (
	Host  = 2
	Guest = 3
)

// An Addr is one end of a stream: a context ID and a port.
type Addr struct {
	CID  uint32
	Port uint32
}

// Network is "vsock".
func (a *Addr) Network() string { return "vsock" }

// String is the address as "host(2):1024" or "guest(3):22".
func (a *Addr) String() string {
	switch a.CID {
	case Host:
		return fmt.Sprintf("host(%d):%d", a.CID, a.Port)
	case Guest:
		return fmt.Sprintf("guest(%d):%d", a.CID, a.Port)
	}
	return fmt.Sprintf("%d:%d", a.CID, a.Port)
}

// ErrDeviceClosed is what Listen and Dial return after Close.
var ErrDeviceClosed = errors.New("vsock: device closed")

// A Device is the sockets of one guest: the host's ports that the guest's
// programs connect to, and the way to the ports that they listen on. It is
// for one guest at a time, and outlives it: the listeners stay for the
// next guest that gets the device, and the streams end with the guest.
type Device struct {
	dev device
}

// New returns the sockets for a guest: Config.Sockets of roomette.Run.
func New() *Device {
	d := &Device{}
	d.dev.init()
	return d
}

// Virtio is the device as the guest's virtio bus takes it. It is for
// Roomette itself.
func (d *Device) Virtio() virtio.Device { return &d.dev }

// Listen opens a port of the host for the guest's programs to connect to.
// Port 0 takes one that is free. A port is open whether a guest runs or
// not: what listens before the guest boots misses no connection.
func (d *Device) Listen(port uint32) (*Listener, error) {
	return d.dev.listen(port, typeStream)
}

// Dial connects to a port that a program of the guest listens on. It waits
// for the guest's kernel to find the device, which it does early as it
// boots, and fails at once where nothing listens: a program that the guest
// starts later is best waited for by having it connect to the host first.
func (d *Device) Dial(ctx context.Context, port uint32) (*Conn, error) {
	return d.dev.dial(ctx, port, typeStream)
}

// ListenSeqpacket is Listen for the guest's sockets of the type
// SOCK_SEQPACKET, whose streams keep the bounds of messages (Conn).
func (d *Device) ListenSeqpacket(port uint32) (*Listener, error) {
	return d.dev.listen(port, typeSeqpacket)
}

// DialSeqpacket is Dial for a program of the guest that listens on a
// socket of the type SOCK_SEQPACKET.
func (d *Device) DialSeqpacket(ctx context.Context, port uint32) (*Conn, error) {
	return d.dev.dial(ctx, port, typeSeqpacket)
}

// Close ends the listeners and the streams. The device is of no use after.
func (d *Device) Close() error {
	d.dev.close()
	return nil
}

// A Listener is a port of the host that the guest connects to.
type Listener struct {
	d    *device
	port uint32
	typ  uint16 // of the guest's sockets that it takes
	mu   sync.Mutex
	cond sync.Cond
	// +checklocks:mu
	queue []*Conn
	// +checklocks:mu
	closed bool
}

// backlog is how many streams wait for Accept before the guest's next
// connection is refused.
const backlog = 256

// Accept waits for the guest to connect.
func (l *Listener) Accept() (net.Conn, error) {
	c, err := l.AcceptVsock()
	if err != nil {
		return nil, err
	}
	return c, nil
}

// AcceptVsock is Accept with the stream as what it is.
func (l *Listener) AcceptVsock() (*Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.queue) == 0 {
		if l.closed {
			return nil, &net.OpError{Op: "accept", Net: "vsock", Addr: l.Addr(), Err: net.ErrClosed}
		}
		l.cond.Wait()
	}
	c := l.queue[0]
	l.queue = l.queue[1:]
	return c, nil
}

// Close frees the port. The streams that were accepted stay; those that
// were not are reset.
func (l *Listener) Close() error {
	l.d.unlisten(l)
	return nil
}

// Addr is the host's context ID and the port.
func (l *Listener) Addr() net.Addr { return &Addr{CID: Host, Port: l.port} }

// Port is the port, which Listen chose if it was given 0.
func (l *Listener) Port() uint32 { return l.port }
