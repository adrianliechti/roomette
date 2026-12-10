//go:build arm64 || amd64

package roomette

import (
	"context"
	"encoding/binary"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/virtio"
)

// A guest has a virtio-balloon device (virtio 1.2, 5.5), through which the
// host gets memory of the guest back, in the two ways that the stock driver
// has, and with nothing for a program to call. One is free page reporting:
// the guest's kernel tells the host which memory it has no use for, in
// blocks of 4 MiB, a while after it became free, and the host gives that
// memory back to its own system. So a guest takes the memory that it uses,
// not what it used at most. The other is the balloon itself, which the host
// inflates when its memory runs short (host.MemoryShort): the driver takes
// pages from the guest's use, dropping page cache for them where it has
// to, and tells the host which, and the host gives them back. Then the
// host lets the guest have them again, and the guest takes memory back as
// it needs it. What the guest gives so is mostly a copy of what the host
// has in its own page cache: the files of its disks and shares.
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

	// How often the host looks at its memory, and how long it leaves a
	// guest alone after it took what the guest could give: the guest's
	// programs may wait for memory while it gives, and what it gives
	// again so soon is little.
	pressurePoll = time.Second
	reclaimPause = 30 * time.Second
)

// memoryShort says whether the host's memory runs short, and reclaimed is
// told how much a guest gave each time it was asked: variables for the
// tests.
var (
	memoryShort = host.MemoryShort
	reclaimed   = func(given int64) {}
)

// watch reclaims the guest's memory whenever the host's runs short, until
// ctx ends.
func (b *balloon) watch(ctx context.Context) {
	tick := time.NewTicker(pressurePoll)
	defer tick.Stop()
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !last.IsZero() && time.Since(last) < reclaimPause || !b.started() || !memoryShort() {
			continue
		}
		reclaimed(b.reclaim(ctx))
		last = time.Now()
	}
}

// reclaim asks the guest for all of its memory until it gives less than a
// mebibyte in half a second, then lets it have its memory again, and
// returns how much it gave. What the guest could spare, such as its page
// cache, is the host's again, and the guest takes memory back as it needs
// it. A guest that gives slowly keeps reclaim until ctx ends.
func (b *balloon) reclaim(ctx context.Context) int64 {
	defer b.ask(0)
	b.ask(MaxMemory / balloonPage)
	// The stock driver gives a mebibyte with each request, and pauses for
	// 200 ms where it found no page to give before it looks again: the
	// guest has given all it can when it gave less for longer.
	const (
		settle = 500 * time.Millisecond
		step   = balloonBatch * balloonPage
	)
	most := b.givenBytes()
	mark, since := most, time.Now()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for time.Since(since) < settle && b.started() {
		select {
		case <-ctx.Done():
			return most
		case <-tick.C:
		}
		n := b.givenBytes()
		most = max(most, n)
		if n >= mark+step {
			mark, since = n, time.Now()
		}
	}
	return most
}

// givenBytes is how much of its memory the guest has given the host: the
// pages of its memory that it named and did not take back, each counted
// once.
func (b *balloon) givenBytes() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return int64(b.given) * balloonPage
}

type balloon struct {
	mu sync.Mutex
	// mem is the guest's memory, which the balloon's page numbers are in,
	// and held has a bit for each of its pages that the guest gave: what
	// the guest says counts once, and only of its memory.
	// +checklocks:mu
	mem []byte
	// +checklocks:mu
	release func([]byte)
	// +checklocks:mu
	held []uint64
	// +checklocks:mu
	queues []*virtio.Queue
	// +checklocks:mu
	chain virtio.Chain
	// +checklocks:mu
	pages []uint32
	// +checklocks:mu
	wake func()
	// report is separate from the inflate and deflate chain. Its buffers
	// belong to the worker until it closes reportDone.
	// +checklocks:mu
	report virtio.Chain
	// +checklocks:mu
	reportDone <-chan struct{}
	// target is how many pages the host asks for, and given how many the
	// guest gave; changed, that the driver has to read target again.
	// +checklocks:mu
	target uint32
	// +checklocks:mu
	given uint32
	// +checklocks:mu
	changed bool
}

// attach gives the balloon the memory of the guest that it is for.
func (b *balloon) attach(mem []byte, release func([]byte)) {
	b.mu.Lock()
	b.mem, b.release = mem, release
	b.mu.Unlock()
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
	if b.reportDone != nil {
		<-b.reportDone
		b.reportDone = nil
	}
	b.report = virtio.Chain{}
	b.queues, b.wake, b.given = nil, nil, 0
	clear(b.held)
	b.mu.Unlock()
}

func (b *balloon) Serve() {
	b.mu.Lock()
	defer b.mu.Unlock()
	select {
	case <-b.reportDone:
		q := b.queues[balloonReports]
		q.Push(b.report.Head, 0)
		q.Interrupt()
		b.reportDone = nil
		b.nextReport(q)
	default:
	}
}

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
	if i == balloonReports {
		b.nextReport(q)
		return
	}
	for q.Pop(&b.chain) {
		b.runs(i == balloonInflate)
		q.Push(b.chain.Head, 0)
		q.Interrupt()
	}
}

// Release one report at a time off the guest CPU, so a slow host discard
// lets the guest run. Only the CPU touches the ring. Serve returns the
// buffers after the last discard and picks up any report already queued.
//
// +checklocks:b.mu
func (b *balloon) nextReport(q *virtio.Queue) {
	if b.reportDone != nil || !q.Pop(&b.report) {
		return
	}
	done := make(chan struct{})
	b.reportDone = done
	bufs, release, wake := b.report.In, b.release, b.wake
	go func() {
		for _, free := range bufs {
			release(free)
		}
		close(done)
		wake()
	}()
}

// +checklocks:b.mu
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

// +checklocks:b.mu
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

// runs has the pages that the chain names given, or taken back, as runs of
// pages that follow each other. The page numbers are the guest's, any 32
// bits and any number of them. Those beyond the memory count for nothing, a
// batch of them is sorted at a time, as the driver sends them in no order,
// and no more are read than the memory has pages: a chain with more names
// some twice.
//
// +checklocks:b.mu
func (b *balloon) runs(given bool) {
	pages := uint32(len(b.mem) / balloonPage)
	if b.held == nil {
		b.held = make([]uint64, (pages+63)/64)
	}
	batch := b.pages[:0]
	left := pages
	for _, buf := range b.chain.Out {
		for ; len(buf) >= 4 && left > 0; buf, left = buf[4:], left-1 {
			if p := binary.LittleEndian.Uint32(buf); p < pages {
				if batch = append(batch, p); len(batch) == balloonBatch {
					batch = b.flush(batch, given)
				}
			}
		}
	}
	b.pages = b.flush(batch, given)
}

// flush is runs for a batch of pages: it returns the batch emptied.
//
// +checklocks:b.mu
func (b *balloon) flush(batch []uint32, given bool) []uint32 {
	width := uint32(os.Getpagesize() / balloonPage)
	slices.Sort(batch)
	for i := 0; i < len(batch); {
		j := i + 1
		for j < len(batch) && batch[j] == batch[j-1]+1 {
			j++
		}
		if given {
			b.inflate(batch[i], uint32(j-i), width, b.release)
		} else {
			b.mark(batch[i], uint32(j-i), false)
		}
		i = j
	}
	return batch[:0]
}

// mark has the n pages from first given, or taken back, and counts those
// that were not so before.
// +checklocks:b.mu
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
