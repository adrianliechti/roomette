//go:build arm64 || amd64

package roomette

import (
	"encoding/binary"
	"io"
	"sync"

	"github.com/adrianliechti/roomette/internal/virtio"
)

// A guest's console, hvc0, is a virtio-console device (virtio 1.2, 5.3)
// with one port, which the stock driver serves. What the guest writes to it
// goes to Config.Console. The host has no input for it.
//
// Until the driver has the device, the kernel writes its messages to WASI's
// standard output: the port's boot console, which hvc0 takes over from.
const (
	consoleSize = 1 << 0 // VIRTIO_CONSOLE_F_SIZE: the window's size

	// The queues of port 0: what the host has for the guest, and what the
	// guest writes.
	consoleReceive  = 0
	consoleTransmit = 1

	consoleQueueSize = 16

	// The window that the guest's programs see.
	consoleColumns = 80
	consoleRows    = 24
)

// consoleOut is Config.Console, to which the virtio console, the boot
// console and a panic's message (WASI's standard output and error) write:
// one write at a time.
type consoleOut struct {
	mu sync.Mutex
	w  io.Writer
}

func (o *consoleOut) Write(p []byte) (int, error) {
	if o.w == nil {
		return len(p), nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.w.Write(p)
}

type console struct {
	out    *consoleOut
	mu     sync.Mutex
	queues []*virtio.Queue
	chain  virtio.Chain
}

func (c *console) ID() uint32       { return virtio.IDConsole }
func (c *console) Features() uint64 { return consoleSize }

// Config is struct virtio_console_config: the window's columns and rows.
func (c *console) Config() []byte {
	b := binary.LittleEndian.AppendUint16(nil, consoleColumns)
	return binary.LittleEndian.AppendUint16(b, consoleRows)
}

func (c *console) Queues() []uint16 { return []uint16{consoleQueueSize, consoleQueueSize} }

func (c *console) Start(_ uint64, queues []*virtio.Queue, _ func()) {
	c.mu.Lock()
	c.queues = queues
	c.mu.Unlock()
}

func (c *console) Stop() {
	c.mu.Lock()
	c.queues = nil
	c.mu.Unlock()
}

func (c *console) Serve() {}

// Kick takes what the guest wrote. The buffers that the driver keeps ready
// for input stay where they are.
func (c *console) Kick(i int) {
	if i != consoleTransmit {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queues) <= consoleTransmit {
		return
	}
	q := c.queues[consoleTransmit]
	written := false
	for q.Pop(&c.chain) {
		for _, b := range c.chain.Out {
			c.out.Write(b)
		}
		q.Push(c.chain.Head, 0)
		written = true
	}
	if written {
		q.Interrupt()
	}
}
