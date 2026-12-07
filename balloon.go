//go:build arm64 || amd64

package roomette

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/virtio"
)

// A guest has a virtio-balloon device (virtio 1.2, 5.5), through which the
// host gets memory of the guest back, in two ways that the stock driver
// has. One is free page reporting: the guest's kernel tells the host which
// memory it has no use for, in blocks of 4 MiB, a while after it became
// free, and the host gives that memory back to its own system. So a guest
// takes the memory that it uses, not what it used at most. The other is
// the balloon itself, with which the host asks for memory (Balloon): the
// driver takes pages from the guest's use, dropping page cache for them
// where it has to, and tells the host which, and the host gives them back.
// The memory comes back to the guest when it writes to it again.
const (
	balloonDeflateOnOOM = 1 << 2 // VIRTIO_BALLOON_F_DEFLATE_ON_OOM
	balloonReporting    = 1 << 5 // VIRTIO_BALLOON_F_REPORTING

	// The queues that a driver has with those features: the two that
	// inflate and deflate the balloon, and the one for the reports.
	balloonInflate   = 0
	balloonDeflate   = 1
	balloonReports   = 2
	balloonQueueSize = 64

	// balloonPage is the size of a page of the balloon, whatever the
	// guest's own pages are.
	balloonPage = 4096
)

// A Balloon asks a running guest for memory back (Config.Balloon). The
// guest gives what it can spare of what the host asks for: memory that is
// free, and page cache that it drops. It keeps what it gave from use until
// the host asks for less again, and with too little memory left for its
// programs it takes some back. A Balloon is for one guest at a time.
//
// Memory that the guest frees comes back to the host without a Balloon, a
// few seconds after: a Balloon is for the memory that the guest still
// uses, such as files that it read.
type Balloon struct {
	dev balloon
}

// Ask asks the guest to give the host n bytes of its memory, in pages of
// 4 KiB, or to take back what it gave beyond that. It returns at once: the
// guest gives the memory a while after, as far as it can (Given).
func (b *Balloon) Ask(n int64) {
	b.dev.ask(uint32(max(0, min(n, MaxMemory)) / balloonPage))
}

// Given is how much of its memory the guest has given the host.
func (b *Balloon) Given() int64 {
	b.dev.mu.Lock()
	defer b.dev.mu.Unlock()
	return int64(b.dev.given) * balloonPage
}

// Reclaim asks the guest for all of its memory until it gives no more for a
// moment, then lets it have its memory again, and returns how much it gave.
// What the guest could spare, such as its page cache, is the host's again,
// and the guest takes memory back as it needs it. Its programs may wait
// for memory while the guest gives. Reclaim fails if the guest's driver
// does not have the device.
func (b *Balloon) Reclaim(ctx context.Context) (int64, error) {
	if !b.dev.started() {
		return 0, errors.New("roomette: the guest has no balloon driver")
	}
	defer b.Ask(0)
	b.Ask(MaxMemory)
	// The stock driver pauses for 200 ms where it found no page to give,
	// and looks again: the guest has given all it can when it gave none
	// for longer.
	const settle = 500 * time.Millisecond
	most, since := b.Given(), time.Now()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for time.Since(since) < settle && b.dev.started() {
		select {
		case <-ctx.Done():
			return most, ctx.Err()
		case <-tick.C:
		}
		if n := b.Given(); n > most {
			most, since = n, time.Now()
		}
	}
	return most, nil
}

type balloon struct {
	// mem is the guest's memory, which the balloon's page numbers are in.
	mem []byte

	mu     sync.Mutex
	queues []*virtio.Queue
	chain  virtio.Chain
	pages  []uint32
	wake   func()
	// target is how many pages the host asks for, and given how many the
	// guest gave; changed, that the driver has to read target again.
	target, given uint32
	changed       bool
}

func (b *balloon) ID() uint32       { return virtio.IDBalloon }
func (b *balloon) Features() uint64 { return balloonDeflateOnOOM | balloonReporting }

// Config is struct virtio_balloon_config: the pages that the host asks
// for, and those that the guest gave.
func (b *balloon) Config() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	config := make([]byte, 8)
	binary.LittleEndian.PutUint32(config, b.target)
	binary.LittleEndian.PutUint32(config[4:], b.given)
	return config
}

func (b *balloon) Queues() []uint16 {
	return []uint16{balloonQueueSize, balloonQueueSize, balloonQueueSize}
}

// Start gives the device to a driver, with an empty balloon: the driver
// reads what the host asks for as it starts.
func (b *balloon) Start(_ uint64, queues []*virtio.Queue, wake func()) {
	b.mu.Lock()
	b.queues, b.wake, b.given, b.changed = queues, wake, 0, false
	b.mu.Unlock()
}

func (b *balloon) Stop() {
	b.mu.Lock()
	b.queues, b.wake, b.given = nil, nil, 0
	b.mu.Unlock()
}

func (b *balloon) Serve() {}

func (b *balloon) ConfigChanged() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	changed := b.changed
	b.changed = false
	return changed
}

func (b *balloon) started() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.queues != nil
}

// ask has the driver told that the host asks for pages.
func (b *balloon) ask(pages uint32) {
	b.mu.Lock()
	b.target = pages
	b.changed = true
	wake := b.wake
	b.mu.Unlock()
	if wake != nil {
		wake()
	}
}

// Kick takes what the driver sends. A chain of the inflating queue is the
// numbers of the pages that the guest gave, which the host gives back to
// its system, and one of the deflating queue those that the guest takes
// back. A report's buffers are the free memory itself, which the guest
// keeps from use until the chain comes back.
func (b *balloon) Kick(i int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if i >= len(b.queues) {
		return
	}
	q := b.queues[i]
	for q.Pop(&b.chain) {
		switch i {
		case balloonInflate:
			b.given += b.discard()
		case balloonDeflate:
			b.given -= min(b.given, b.count())
		case balloonReports:
			for _, free := range b.chain.In {
				host.Discard(free)
			}
		}
		q.Push(b.chain.Head, 0)
		q.Interrupt()
	}
}

// count is how many page numbers the chain has.
func (b *balloon) count() uint32 {
	return uint32(virtio.Size(b.chain.Out) / 4)
}

// discard gives the host the pages of the chain, as runs of pages that
// follow each other, and returns how many pages it had. The driver sends
// its page numbers in one buffer.
func (b *balloon) discard() uint32 {
	b.pages = b.pages[:0]
	for _, buf := range b.chain.Out {
		for ; len(buf) >= 4; buf = buf[4:] {
			b.pages = append(b.pages, binary.LittleEndian.Uint32(buf))
		}
	}
	slices.Sort(b.pages)
	for i := 0; i < len(b.pages); {
		j := i + 1
		for j < len(b.pages) && b.pages[j] == b.pages[j-1]+1 {
			j++
		}
		// The numbers are the guest's: any 32 bits.
		start, end := uint64(b.pages[i])*balloonPage, (uint64(b.pages[j-1])+1)*balloonPage
		if end <= uint64(len(b.mem)) {
			host.Discard(b.mem[start:end])
		}
		i = j
	}
	return uint32(len(b.pages))
}
