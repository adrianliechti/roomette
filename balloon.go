//go:build arm64 || amd64

package roomette

import (
	"sync"
	"sync/atomic"

	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/virtio"
)

// A guest has a virtio-balloon device (virtio 1.2, 5.5) for one of the
// things that the stock driver does with it: free page reporting. The
// guest's kernel tells the host which memory it has no use for, in blocks of
// 4 MiB, a while after it became free, and the host gives that memory back
// to its own system. So a guest takes the memory that it uses, not what it
// used at most. The memory comes back when the guest writes to it again.
//
// The host asks the guest for no memory: the balloon stays empty.
const (
	balloonReporting = 1 << 5 // VIRTIO_BALLOON_F_REPORTING

	// The queues that a driver has with that feature alone: the two that
	// inflate and deflate the balloon, and the one for the reports.
	balloonReports   = 2
	balloonQueueSize = 64
)

type balloon struct {
	mu     sync.Mutex
	queues []*virtio.Queue
	chain  virtio.Chain
	// discarded is how many bytes the guest reported free, all in all.
	discarded atomic.Uint64
}

func (b *balloon) ID() uint32       { return virtio.IDBalloon }
func (b *balloon) Features() uint64 { return balloonReporting }

// Config is struct virtio_balloon_config: no pages asked of the guest.
func (b *balloon) Config(uint32, []byte) {}

func (b *balloon) Queues() []uint16 {
	return []uint16{balloonQueueSize, balloonQueueSize, balloonQueueSize}
}

func (b *balloon) Start(_ uint64, queues []*virtio.Queue, _ func()) {
	b.mu.Lock()
	b.queues = queues
	b.mu.Unlock()
}

func (b *balloon) Stop() {
	b.mu.Lock()
	b.queues = nil
	b.mu.Unlock()
}

func (b *balloon) Serve() {}

// Kick takes a report: the buffers of a chain are the free memory itself,
// which the guest keeps from use until the chain comes back.
func (b *balloon) Kick(i int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if i >= len(b.queues) {
		return
	}
	q := b.queues[i]
	for q.Pop(&b.chain) {
		if i == balloonReports {
			for _, free := range b.chain.In {
				host.Discard(free)
				b.discarded.Add(uint64(len(free)))
			}
		}
		q.Push(b.chain.Head, 0)
		q.Interrupt()
	}
}
