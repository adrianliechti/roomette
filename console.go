//go:build arm64 || amd64

package roomette

import (
	"context"
	"encoding/binary"
	"io"
	"sync"

	"github.com/adrianliechti/roomette/internal/virtio"
)

// A guest's console, hvc0, is a virtio-console device (virtio 1.2, 5.3)
// with one port, which the stock driver serves. What the guest writes to it
// goes to Config.Console, and what Config.ConsoleInput has goes to the
// buffers that the driver keeps ready for input.
//
// Until the driver has the device, the kernel writes its messages to WASI's
// standard output: the port's boot console, which hvc0 takes over from.
//
// Input waits until the guest runs its first program. The driver drops
// what comes before its port is set up, and a device with one port
// (without VIRTIO_CONSOLE_F_MULTIPORT) is not told when that is; it is
// done before the kernel starts init.
const (
	consoleSize = 1 << 0 // VIRTIO_CONSOLE_F_SIZE: the window's size

	// The queues of port 0: what the host has for the guest, and what the
	// guest writes.
	consoleReceive  = 0
	consoleTransmit = 1

	consoleQueueSize = 16

	// How much of Config.ConsoleInput the host reads ahead of the guest:
	// this many reads of at most consoleRead bytes.
	consoleBacklog = 16
	consoleRead    = 4096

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
	out *consoleOut
	// in has what readConsole read of Config.ConsoleInput, a read at a
	// time; nil without input.
	in <-chan []byte
	mu sync.Mutex
	// +checklocks:mu
	queues []*virtio.Queue
	// +checklocks:mu
	wake func()
	// +checklocks:mu
	chain virtio.Chain
	// pending is the rest of a read that the driver had no room for yet.
	// +checklocks:mu
	pending []byte
	// open: the guest runs programs, and input may go to it (begin).
	// +checklocks:mu
	open bool
}

// begin lets input go to the guest, which runs its first program now.
func (c *console) begin() {
	c.mu.Lock()
	c.open = true
	c.mu.Unlock()
	c.woken()
}

// readConsole hands what r has to the console, a read at a time, until r
// ends or ctx does: Run's. A read that is under way when the guest ends is
// lost, and Run does not wait for it.
func readConsole(ctx context.Context, r io.Reader, to chan<- []byte, woken func()) {
	for ctx.Err() == nil {
		buf := make([]byte, consoleRead)
		n, err := r.Read(buf)
		if n > 0 {
			select {
			case to <- buf[:n]:
				woken()
			case <-ctx.Done():
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// woken has a CPU of the guest call Serve, once the driver has the device.
func (c *console) woken() {
	c.mu.Lock()
	wake := c.wake
	c.mu.Unlock()
	if wake != nil {
		wake()
	}
}

func (c *console) ID() uint32       { return virtio.IDConsole }
func (c *console) Features() uint64 { return consoleSize }

// Config is struct virtio_console_config: the window's columns and rows.
func (c *console) Config() []byte {
	b := binary.LittleEndian.AppendUint16(nil, consoleColumns)
	return binary.LittleEndian.AppendUint16(b, consoleRows)
}

func (c *console) Queues() []uint16 { return []uint16{consoleQueueSize, consoleQueueSize} }

func (c *console) Start(_ uint64, queues []*virtio.Queue, wake func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queues, c.wake = queues, wake
	c.fill()
}

func (c *console) Stop() {
	c.mu.Lock()
	c.queues, c.wake = nil, nil
	c.mu.Unlock()
}

// Serve gives the guest the input that came since.
func (c *console) Serve() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fill()
}

// fill copies the input that the host has to the buffers that the driver
// keeps ready, as far as these go. The caller holds mu.
//
// +checklocks:c.mu
func (c *console) fill() {
	if !c.open || len(c.queues) <= consoleReceive {
		return
	}
	q := c.queues[consoleReceive]
	delivered := false
	for {
		if len(c.pending) == 0 {
			select {
			case c.pending = <-c.in:
			default:
			}
		}
		if len(c.pending) == 0 || !q.Pop(&c.chain) {
			break
		}
		n := virtio.Write(c.chain.In, c.pending)
		c.pending = c.pending[n:]
		q.Push(c.chain.Head, uint32(n))
		delivered = true
	}
	if delivered {
		q.Interrupt()
	}
}

// Kick takes what the guest wrote, or the buffers that the driver has
// ready for input again.
func (c *console) Kick(i int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i == consoleReceive {
		c.fill()
		return
	}
	if i != consoleTransmit || len(c.queues) <= consoleTransmit {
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
