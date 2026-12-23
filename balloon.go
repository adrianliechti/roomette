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
// has, and with nothing for a program to call; and through which the guest
// says how it uses its memory (MemoryStats). One is free page reporting:
// the guest's kernel tells the host which memory it has no use for, in
// blocks of 4 MiB, a while after it became free, and the host gives that
// memory back to its own system. So a guest takes the memory that it uses,
// not what it used at most. The other is the balloon itself, which the host
// inflates when its memory runs short (host.MemoryShort): the driver takes
// pages from the guest's use, dropping page cache for them where it has
// to, and tells the host which, and the host gives them back. Then the
// host lets the guest have them again, and the guest takes memory back as
// it needs it. What the guest gives so is mostly a copy of what the host
// has in its own page cache: the files of its disks and shares. The host
// asks for as much as the guest's kernel counts as available, which it
// says first, and else for all.
const (
	balloonStats        = 1 << 1 // VIRTIO_BALLOON_F_STATS_VQ
	balloonDeflateOnOOM = 1 << 2 // VIRTIO_BALLOON_F_DEFLATE_ON_OOM
	balloonReporting    = 1 << 5 // VIRTIO_BALLOON_F_REPORTING

	// The queues that a driver has with those features: the two that
	// inflate and deflate the balloon, the one for the statistics, and the
	// one for the reports, which is the third for a driver that takes no
	// statistics: a driver numbers the queues that it has one after the
	// other.
	balloonInflate   = 0
	balloonDeflate   = 1
	balloonStatsQ    = 2
	balloonReports   = 3
	balloonQueueSize = 64

	// The statistics are records of a 16-bit tag and a 64-bit value; the
	// stock driver sends at most balloonStatsMax of them.
	balloonStatRecord = 10
	balloonStatsMax   = 16
	// statsWait is how long reclaim waits for the guest's statistics.
	statsWait = time.Second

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
//
// It asks for what the guest's kernel counts as available (MemAvailable),
// free memory and the caches that it would drop, where the guest says so
// within statsWait: once the guest gave that, reclaim is over. A guest's
// own programs then do not wait for memory that the balloon took from them.
func (b *balloon) reclaim(ctx context.Context) int64 {
	defer b.ask(0)
	target := int64(MaxMemory)
	asking, cancel := context.WithTimeout(ctx, statsWait)
	if s, err := b.memoryStats(asking); err == nil {
		target = min(target, b.givenBytes()+int64(s.Available))
	}
	cancel()
	b.ask(uint32(target / balloonPage))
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
	for time.Since(since) < settle && b.started() && most < target/balloonPage*balloonPage {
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
	// reports are the chains of the reports that the host works on, and
	// reported what goes back to the driver for them. Their buffers belong
	// to the worker until it closes reportDone.
	// +checklocks:mu
	reports []virtio.Chain
	// +checklocks:mu
	reported []virtio.Used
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

	// The driver's queues for the statistics and for the reports, by their
	// numbers among those that it has; statsQ is -1 without statistics.
	// +checklocks:mu
	statsQ int
	// +checklocks:mu
	reportsQ int
	// The driver keeps a buffer of its statistics with the device, which
	// the host returns when it wants them (want): the driver then sends
	// another with what they are now (virtio 1.2, 5.5.6.3). statsBuf is
	// the head of that buffer's chain while the host has it (holding). stats is what the last
	// said; each one that comes closes statsCame and counts in statsSeen.
	// +checklocks:mu
	statsBuf uint16
	// +checklocks:mu
	holding bool
	// +checklocks:mu
	want bool
	// +checklocks:mu
	stats MemoryStats
	// +checklocks:mu
	statsSeen uint64
	// +checklocks:mu
	statsCame chan struct{}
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

func (b *balloon) ID() uint32 { return virtio.IDBalloon }
func (b *balloon) Features() uint64 {
	return balloonStats | balloonDeflateOnOOM | balloonReporting
}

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
	return []uint16{balloonQueueSize, balloonQueueSize, balloonQueueSize, balloonQueueSize}
}

// Start gives the device to a driver, with an empty balloon: the driver
// reads what the host asks for as it starts.
func (b *balloon) Start(features uint64, queues []*virtio.Queue, wake func()) {
	b.mu.Lock()
	b.queues, b.wake, b.given, b.changed = queues, wake, 0, false
	b.statsQ, b.reportsQ = balloonStatsQ, balloonReports
	if features&balloonStats == 0 {
		b.statsQ, b.reportsQ = -1, balloonReports-1
	}
	clear(b.held)
	b.mu.Unlock()
}

func (b *balloon) Stop() {
	b.mu.Lock()
	if b.reportDone != nil {
		<-b.reportDone
		b.reportDone = nil
	}
	b.reports, b.reported = nil, nil
	b.queues, b.wake, b.given = nil, nil, 0
	clear(b.held)
	b.holding, b.want = false, false
	// Whoever waits for statistics hears that none come.
	if b.statsCame != nil {
		close(b.statsCame)
		b.statsCame = nil
	}
	b.mu.Unlock()
}

// Serve returns the reports that the host is done with, and the driver's
// buffer of statistics when the host wants new ones.
func (b *balloon) Serve() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.want && b.holding {
		q := b.queues[b.statsQ]
		q.Push(b.statsBuf, 0)
		q.Interrupt()
		b.holding, b.want = false, false
	}
	select {
	case <-b.reportDone:
		q := b.queues[b.reportsQ]
		q.PushAll(b.reported)
		q.Interrupt()
		b.reportDone = nil
		b.takeReports(q)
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
	switch i {
	case b.reportsQ:
		b.takeReports(q)
		return
	case b.statsQ:
		b.takeStats(q)
		return
	}
	for q.Pop(&b.chain) {
		b.runs(i == balloonInflate)
		q.Push(b.chain.Head, 0)
		q.Interrupt()
	}
}

// takeStats takes the driver's buffer of statistics, which says how the
// guest uses its memory now, and keeps it until the host wants new ones.
// The stock driver has one: one that came before goes back as it was.
//
// +checklocks:b.mu
func (b *balloon) takeStats(q *virtio.Queue) {
	var c virtio.Chain
	for q.Pop(&c) {
		if b.holding {
			q.Push(b.statsBuf, 0)
			q.Interrupt()
		}
		b.stats = parseStats(c.Out)
		b.statsBuf, b.holding, b.want = c.Head, true, false
		b.statsSeen++
		if b.statsCame != nil {
			close(b.statsCame)
			b.statsCame = nil
		}
	}
}

// parseStats reads the records of a buffer of statistics, each a tag and a
// value (struct virtio_balloon_stat). A tag that it does not know counts
// for nothing.
func parseStats(bufs [][]byte) MemoryStats {
	var raw [balloonStatRecord * balloonStatsMax]byte
	n := virtio.Read(raw[:], bufs)
	var s MemoryStats
	for r := raw[:n-n%balloonStatRecord]; len(r) > 0; r = r[balloonStatRecord:] {
		v := binary.LittleEndian.Uint64(r[2:])
		switch binary.LittleEndian.Uint16(r) {
		case 0: // VIRTIO_BALLOON_S_SWAP_IN
			s.SwapIn = v
		case 1: // VIRTIO_BALLOON_S_SWAP_OUT
			s.SwapOut = v
		case 2: // VIRTIO_BALLOON_S_MAJFLT
			s.MajorFaults = v
		case 3: // VIRTIO_BALLOON_S_MINFLT, which counts all of them
			s.Faults = v
		case 4: // VIRTIO_BALLOON_S_MEMFREE
			s.Free = v
		case 5: // VIRTIO_BALLOON_S_MEMTOT
			s.Total = v
		case 6: // VIRTIO_BALLOON_S_AVAIL
			s.Available = v
		case 7: // VIRTIO_BALLOON_S_CACHES
			s.Caches = v
		case 10: // VIRTIO_BALLOON_S_OOM_KILL
			s.OOMKills = v
		case 11: // VIRTIO_BALLOON_S_ALLOC_STALL
			s.AllocStalls = v
		}
	}
	return s
}

// memoryStats asks the guest's driver for its statistics, and waits for
// them: ErrNoStats where there is no driver, or one without statistics, or
// where the driver let go of the device meanwhile.
func (b *balloon) memoryStats(ctx context.Context) (MemoryStats, error) {
	b.mu.Lock()
	if b.queues == nil || b.statsQ < 0 {
		b.mu.Unlock()
		return MemoryStats{}, ErrNoStats
	}
	seen := b.statsSeen
	if b.statsCame == nil {
		b.statsCame = make(chan struct{})
	}
	came, wake := b.statsCame, b.wake
	b.want = true
	b.mu.Unlock()
	wake()
	select {
	case <-came:
	case <-ctx.Done():
		return MemoryStats{}, ctx.Err()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.statsSeen == seen {
		return MemoryStats{}, ErrNoStats
	}
	return b.stats, nil
}

// takeReports has the memory of every report that the driver sent released,
// off the guest CPU, so a slow host discard lets the guest run. Only the CPU
// touches the ring. Serve returns the buffers after the last discard and
// takes the reports that came meanwhile.
//
// Since Linux 7.4 the driver sends each block of a report as a chain of its
// own, up to 32 at once, and waits for all of them. They go back together:
// each on its own would take a CPU of the guest out of idle once a block.
//
// +checklocks:b.mu
func (b *balloon) takeReports(q *virtio.Queue) {
	if b.reportDone != nil {
		return
	}
	b.reported = b.reported[:0]
	// The driver has no more than its queue holds with the device.
	for n := range balloonQueueSize {
		if n == len(b.reports) {
			b.reports = append(b.reports, virtio.Chain{})
		}
		c := &b.reports[n]
		if !q.Pop(c) {
			break
		}
		b.reported = append(b.reported, virtio.Used{Head: c.Head})
	}
	if len(b.reported) == 0 {
		return
	}
	done := make(chan struct{})
	b.reportDone = done
	reports, release, wake := b.reports[:len(b.reported)], b.release, b.wake
	go func() {
		for _, c := range reports {
			for _, free := range c.In {
				release(free)
			}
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
