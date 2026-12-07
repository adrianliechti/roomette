//go:build arm64 || amd64

package roomette

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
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
	// balloonBatch is how many page numbers of a request are sorted
	// together into runs: the stock driver sends no more with one.
	balloonBatch = 256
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
	dev     balloon
	reclaim sync.Mutex // one Reclaim at a time
}

// Ask asks the guest to give the host n bytes of its memory, in pages of
// 4 KiB, or to take back what it gave beyond that. It returns at once: the
// guest gives the memory a while after, as far as it can (Given).
func (b *Balloon) Ask(n int64) {
	b.dev.ask(uint32(max(0, min(n, MaxMemory)) / balloonPage))
}

// Given is how much of its memory the guest has given the host: the pages
// of its memory that it named and did not take back, each counted once.
func (b *Balloon) Given() int64 {
	b.dev.mu.Lock()
	defer b.dev.mu.Unlock()
	return int64(b.dev.given) * balloonPage
}

// Reclaim asks the guest for all of its memory until it gives less than a
// mebibyte in half a second, then lets it have its memory again, and
// returns how much it gave. What the guest could spare, such as its page
// cache, is the host's again, and the guest takes memory back as it needs
// it. Its programs may wait for memory while the guest gives. A guest that
// gives slowly keeps Reclaim until ctx ends. Reclaim fails if the guest's
// driver does not have the device, and one Reclaim waits for another.
func (b *Balloon) Reclaim(ctx context.Context) (int64, error) {
	b.reclaim.Lock()
	defer b.reclaim.Unlock()
	if !b.dev.started() {
		return 0, errors.New("roomette: the guest has no balloon driver")
	}
	defer b.Ask(0)
	b.Ask(MaxMemory)
	// The stock driver gives a mebibyte with each request, and pauses for
	// 200 ms where it found no page to give before it looks again: the
	// guest has given all it can when it gave less for longer.
	const (
		settle = 500 * time.Millisecond
		step   = balloonBatch * balloonPage
	)
	most := b.Given()
	mark, since := most, time.Now()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for time.Since(since) < settle && b.dev.started() {
		select {
		case <-ctx.Done():
			return most, ctx.Err()
		case <-tick.C:
		}
		n := b.Given()
		most = max(most, n)
		if n >= mark+step {
			mark, since = n, time.Now()
		}
	}
	return most, nil
}

type balloon struct {
	mu sync.Mutex
	// mem is the guest's memory, which the balloon's page numbers are in,
	// and held has a bit for each of its pages that the guest gave: what
	// the guest says counts once, and only of its memory.
	mem     []byte
	release func([]byte)
	held    []uint64
	queues  []*virtio.Queue
	chain   virtio.Chain
	pages   []uint32
	wake    func()
	// target is how many pages the host asks for, and given how many the
	// guest gave; changed, that the driver has to read target again.
	target, given uint32
	changed       bool
}

// attach gives the balloon the memory of the guest that it is for, and
// reports whether it had none: it is for one guest at a time.
func (b *balloon) attach(mem []byte, release func([]byte)) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.mem != nil {
		return false
	}
	b.mem, b.release = mem, release
	return true
}

// detach takes the memory away when the guest has ended.
func (b *balloon) detach() {
	b.mu.Lock()
	b.mem, b.release, b.held, b.given = nil, nil, nil, 0
	b.mu.Unlock()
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
	clear(b.held)
	b.mu.Unlock()
}

func (b *balloon) Stop() {
	b.mu.Lock()
	b.queues, b.wake, b.given = nil, nil, 0
	clear(b.held)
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
			width := uint32(os.Getpagesize() / balloonPage)
			b.runs(func(first, n uint32) { b.inflate(first, n, width, b.release) })
		case balloonDeflate:
			b.runs(func(first, n uint32) { b.mark(first, n, false) })
		case balloonReports:
			for _, free := range b.chain.In {
				host.Discard(free)
			}
		}
		q.Push(b.chain.Head, 0)
		q.Interrupt()
	}
}

func (b *balloon) inflate(first, n, width uint32, discard func([]byte)) {
	b.mark(first, n, true)
	// A host page may contain several balloon pages, which can arrive in
	// separate requests. Include a partial end once all of it is held.
	start, end := first/width*width, (first+n+width-1)/width*width
	if start < first && !b.holdsPage(start, width) {
		start += width
	}
	if end > first+n && !b.holdsPage(end-width, width) {
		end -= width
	}
	if start < end {
		discard(b.mem[uint64(start)*balloonPage : uint64(end)*balloonPage])
	}
}

func (b *balloon) holdsPage(first, width uint32) bool {
	if uint64(first+width)*balloonPage > uint64(len(b.mem)) {
		return false
	}
	for p := first; p < first+width; p++ {
		if b.held[p/64]&(uint64(1)<<(p%64)) == 0 {
			return false
		}
	}
	return true
}

// runs calls f for the pages that the chain names, as runs of pages that
// follow each other: first and how many. The page numbers are the guest's,
// any 32 bits and any number of them. Those beyond the memory count for
// nothing, a batch of them is sorted at a time, as the driver sends them in
// no order, and no more are read than the memory has pages: a chain with
// more names some twice.
func (b *balloon) runs(f func(first, n uint32)) {
	pages := uint32(len(b.mem) / balloonPage)
	if b.held == nil {
		b.held = make([]uint64, (pages+63)/64)
	}
	batch := b.pages[:0]
	flush := func() {
		slices.Sort(batch)
		for i := 0; i < len(batch); {
			j := i + 1
			for j < len(batch) && batch[j] == batch[j-1]+1 {
				j++
			}
			f(batch[i], uint32(j-i))
			i = j
		}
		batch = batch[:0]
	}
	left := pages
	for _, buf := range b.chain.Out {
		for ; len(buf) >= 4 && left > 0; buf, left = buf[4:], left-1 {
			if p := binary.LittleEndian.Uint32(buf); p < pages {
				if batch = append(batch, p); len(batch) == balloonBatch {
					flush()
				}
			}
		}
	}
	flush()
	b.pages = batch
}

// mark has the n pages from first given, or taken back, and counts those
// that were not so before.
func (b *balloon) mark(first, n uint32, given bool) {
	for p := first; p < first+n; p++ {
		word, bit := &b.held[p/64], uint64(1)<<(p%64)
		switch {
		case given && *word&bit == 0:
			*word |= bit
			b.given++
		case !given && *word&bit != 0:
			*word &^= bit
			b.given--
		}
	}
}
