//go:build arm64 || amd64

package roomette

import (
	"crypto/rand"
	"sync"

	"github.com/adrianliechti/roomette/internal/virtio"
)

// A guest has a virtio-rng device (virtio 1.2, 5.4), which fills every
// buffer that the driver sends with the host's random numbers (crypto/rand).
// The guest's kernel reads it as /dev/hwrng, and its hwrng thread mixes what
// it reads into the kernel's own generator whenever that one wants more, so
// /dev/random and getrandom() are seeded by the host for as long as the
// guest runs, not only at boot.
type entropy struct {
	mu sync.Mutex
	// +checklocks:mu
	queue *virtio.Queue
	// +checklocks:mu
	chain virtio.Chain
}

func (e *entropy) ID() uint32       { return virtio.IDEntropy }
func (e *entropy) Features() uint64 { return 0 }
func (e *entropy) Config() []byte   { return nil }
func (e *entropy) Queues() []uint16 { return []uint16{64} }

func (e *entropy) Start(_ uint64, queues []*virtio.Queue, _ func()) {
	e.mu.Lock()
	e.queue = queues[0]
	e.mu.Unlock()
}

func (e *entropy) Stop() {
	e.mu.Lock()
	e.queue = nil
	e.mu.Unlock()
}

func (e *entropy) Serve() {}

// entropyMost is the most bytes that one request gets. The driver asks
// for a page or less; a request may be for as much as the guest's memory,
// and gets fewer bytes than it asked for, as a device may answer.
const entropyMost = 64 << 10

// Kick answers the driver's requests: the buffers that it may write, full,
// up to entropyMost bytes.
func (e *entropy) Kick(int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	q := e.queue
	for q != nil && q.Pop(&e.chain) {
		n := 0
		for _, b := range e.chain.In {
			b = b[:min(len(b), entropyMost-n)]
			rand.Read(b)
			n += len(b)
		}
		q.Push(e.chain.Head, uint32(n))
		q.Interrupt()
	}
}
