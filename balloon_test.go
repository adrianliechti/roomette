//go:build arm64 || amd64

package roomette

import (
	"bytes"
	"context"
	"encoding/binary"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/virtio/virtiotest"
)

func TestBalloonDiscardsWholeHostPages(t *testing.T) {
	const width = 4
	const hostBytes = width * balloonPage
	const pages = 256
	b := new(balloon)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mem, b.held = make([]byte, pages*balloonPage), make([]uint64, pages/64)
	all := b.mem
	discards := 0
	discard := func(mem []byte) {
		t.Helper()
		if len(mem) < hostBytes {
			return // the host cannot discard a partial page
		}
		if len(mem) != hostBytes || &mem[0] != &all[hostBytes] {
			t.Fatal("discard must cover the complete second host page")
		}
		discards++
	}
	// One side of the host page comes on a different request. The rest of
	// the guest must retain its contents until the last PFN is inflated.
	b.inflate(width+1, width-1, width, discard)
	if discards != 0 {
		t.Fatal("discarded a host page before all of its balloon pages were held")
	}
	b.inflate(width, 1, width, discard)
	if discards != 1 {
		t.Fatalf("completed host page discarded %d times, want once", discards)
	}
}

// pfns is the le32 page numbers that a driver sends for pages first to
// first+n.
func pfns(first, n uint32) []byte {
	b := make([]byte, 4*n)
	for i := range n {
		binary.LittleEndian.PutUint32(b[4*i:], first+i)
	}
	return b
}

// balloonConfig is what the driver reads of the configuration: the pages
// that the host asks for, and those that the guest gave.
func balloonConfig(d *virtiotest.Driver) (target, given uint32) {
	c := d.Config(0, 8)
	return binary.LittleEndian.Uint32(c), binary.LittleEndian.Uint32(c[4:])
}

// The host asks for pages through the configuration, and the driver gives
// and takes them back on the inflating and deflating queues.
func TestBalloonInflates(t *testing.T) {
	var bal balloon
	d := virtiotest.New(t, &bal, 1<<20)
	bal.attach(d.Mem, host.Discard)
	if want := uint64(balloonStats | balloonDeflateOnOOM | balloonReporting); d.Features&0xffffff != want {
		t.Fatalf("features %#x, want %#x", d.Features, want)
	}

	generation := d.Generation()
	bal.ask(16)
	select {
	case <-d.Woken:
	default:
		t.Fatal("asking did not wake a CPU")
	}
	if !d.Poll() {
		t.Fatal("a change of the configuration did not interrupt")
	}
	if status := d.Interrupt(); status&2 == 0 {
		t.Fatalf("interrupt status %#x, want the configuration's bit", status)
	}
	if got := d.Generation(); got == generation {
		t.Fatal("the configuration's generation did not change")
	}
	if target, given := balloonConfig(d); target != 16 || given != 0 {
		t.Fatalf("config target %d given %d, want 16 and 0", target, given)
	}

	// The guest gives pages 100 to 115, which it wrote to before.
	pages := d.Mem[100*balloonPage : 116*balloonPage]
	for i := range pages {
		pages[i] = 0xa5
	}
	d.Add(balloonInflate, [][]byte{pfns(100, 16)})
	if !d.Kick(balloonInflate) {
		t.Fatal("inflating did not interrupt")
	}
	if used := d.Used(balloonInflate); len(used) != 1 {
		t.Fatalf("%d chains returned, want 1", len(used))
	}
	if got := bal.givenBytes(); got != 64<<10 {
		t.Fatalf("given %d, want %d", got, 64<<10)
	}
	if _, given := balloonConfig(d); given != 16 {
		t.Fatalf("config given %d, want 16", given)
	}
	// On Linux, the host's system has the pages back, and they are zero
	// to the guest when it uses them again.
	if runtime.GOOS == "linux" && !bytes.Equal(pages, make([]byte, len(pages))) {
		t.Error("the pages that the guest gave still have what it wrote")
	}

	// It takes 8 back, and asks for no more.
	d.Add(balloonDeflate, [][]byte{pfns(100, 8)})
	d.Kick(balloonDeflate)
	d.Used(balloonDeflate)
	if got := bal.givenBytes(); got != 32<<10 {
		t.Fatalf("given %d after deflating, want %d", got, 32<<10)
	}
	// Page numbers beyond the memory are not the host's to give back, nor
	// is the last number there is, after which there is none. They count
	// for nothing.
	d.Add(balloonInflate, [][]byte{pfns(1<<20, 4)})
	d.Add(balloonInflate, [][]byte{pfns(1<<32-2, 2)})
	d.Kick(balloonInflate)
	if got := bal.givenBytes(); got != 32<<10 {
		t.Fatalf("given %d, want %d", got, 32<<10)
	}
	// A page counts once, however often the guest names it, and one that
	// it did not give is not taken back.
	d.Add(balloonInflate, [][]byte{pfns(108, 2), pfns(108, 2), pfns(110, 6)})
	d.Add(balloonDeflate, [][]byte{pfns(200, 8)})
	d.Kick(balloonInflate)
	d.Kick(balloonDeflate)
	if got := bal.givenBytes(); got != 32<<10 {
		t.Fatalf("given %d, want %d", got, 32<<10)
	}
}

// One request may name any page numbers and any number of them, in buffers
// that are the same memory over and over: the host keeps no more of them
// than a batch, and counts no page that the guest does not have.
func TestBalloonManyPageNumbers(t *testing.T) {
	var bal balloon
	const size = 4 << 20
	d := virtiotest.New(t, &bal, size)
	bal.attach(d.Mem, host.Discard)
	// The numbers are of the guest's upper half and of as much beyond it:
	// the queue and the numbers themselves are in the lower half, which
	// the host does not discard under them.
	at, buf := d.Alloc(1 << 20)
	if at+1<<20 > size/2 {
		t.Fatalf("the page numbers are at %#x", at)
	}
	for i := 0; i < len(buf); i += 4 {
		binary.LittleEndian.PutUint32(buf[i:], 512+uint32(i/4)%1024)
	}
	// One chain of three descriptors, each of the same mebibyte.
	const desc, avail = 4096, 4096 + 16*64
	for i := range 3 {
		e := d.Mem[desc+16*i:]
		binary.LittleEndian.PutUint64(e, at)
		binary.LittleEndian.PutUint32(e[8:], 1<<20)
		binary.LittleEndian.PutUint16(e[12:], uint16(1&^(i/2))) // next, but for the last
		binary.LittleEndian.PutUint16(e[14:], uint16(i+1))
	}
	binary.LittleEndian.PutUint16(d.Mem[avail+4:], 0)
	binary.LittleEndian.PutUint16(d.Mem[avail+2:], 1)
	d.Kick(balloonInflate)
	if held := cap(bal.pages); held > balloonBatch {
		t.Errorf("the host kept %d page numbers of one request", held)
	}
	// 1024 page numbers are read, as many as the guest has pages, and
	// half of them are pages of the guest.
	if got := bal.givenBytes(); got != 512*balloonPage {
		t.Errorf("given %d, want %d", got, 512*balloonPage)
	}
}

// A guest that gives a page now and then does not keep reclaim.
func TestBalloonReclaimSettles(t *testing.T) {
	var bal balloon
	d := virtiotest.New(t, &bal, 1<<20)
	bal.attach(d.Mem, host.Discard)
	done, driven := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(driven)
		for page := uint32(0); ; page++ {
			select {
			case <-done:
				return
			case <-time.After(100 * time.Millisecond):
			}
			d.Add(balloonInflate, [][]byte{pfns(page%200, 1)})
			d.Kick(balloonInflate)
			d.Used(balloonInflate)
		}
	}()
	defer func() { close(done); <-driven }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	bal.reclaim(ctx)
	if ctx.Err() != nil {
		t.Error("reclaim did not settle")
	}
}

// A slow release leaves the guest CPU free. The driver sends each block of a
// report as a chain of its own, which it gets back together, with one
// interrupt, once the worker has released all of them; what it sends
// meanwhile is the next report.
func TestBalloonReports(t *testing.T) {
	synctest.Test(t, testBalloonReports)
}

func testBalloonReports(t *testing.T) {
	var bal balloon
	d := virtiotest.New(t, &bal, 1<<20)
	releasing := make(chan []byte, 1)
	resume := make(chan struct{})
	bal.attach(d.Mem, func(pages []byte) {
		releasing <- pages
		<-resume
	})
	report := func(blocks ...[]int) []*virtiotest.Request {
		var reqs []*virtiotest.Request
		for _, sizes := range blocks {
			reqs = append(reqs, d.Add(balloonReports, nil, sizes...))
		}
		if d.Kick(balloonReports) {
			t.Error("a pending report interrupted the guest")
		}
		return reqs
	}
	released := func(want []byte) {
		t.Helper()
		pages := <-releasing
		if len(pages) != len(want) || &pages[0] != &want[0] {
			t.Error("the reclaimer got the wrong pages")
		}
		if used := d.Used(balloonReports); len(used) != 0 {
			t.Error("the driver got its pages back before the host released them")
		}
	}
	first := report([]int{3 * balloonPage, balloonPage}, []int{balloonPage}, []int{2 * balloonPage})
	released(first[0].In[0])
	second := report([]int{balloonPage}, []int{balloonPage})
	resume <- struct{}{}
	released(first[0].In[1])
	resume <- struct{}{}
	for _, req := range first[1:] {
		released(req.In[0])
		resume <- struct{}{}
	}
	for i, reqs := range [][]*virtiotest.Request{first, second} {
		<-d.Woken
		if !d.Poll() {
			t.Error("a completed report did not interrupt")
		}
		used := d.Used(balloonReports)
		if len(used) != len(reqs) {
			t.Fatalf("returned %v, want %d blocks", used, len(reqs))
		}
		for j, req := range reqs {
			if used[j].Head != req.Head {
				t.Errorf("returned %v, want block %d", used[j], req.Head)
			}
		}
		if i == 0 {
			for _, req := range second {
				released(req.In[0])
				resume <- struct{}{}
			}
		}
	}
	if bal.givenBytes() != 0 {
		t.Fatal("reported memory counts as given")
	}

	// Reset must wait for an outstanding release before the guest can
	// reuse the memory. Its old completion is then stale.
	d.Add(balloonReports, nil, balloonPage)
	d.Kick(balloonReports)
	<-releasing
	stopped := make(chan struct{})
	go func() {
		bal.Stop()
		close(stopped)
	}()
	synctest.Wait()
	select {
	case <-stopped:
		t.Error("reset returned while the reclaimer still owned guest pages")
	default:
	}
	close(resume)
	<-stopped
	<-d.Woken
	if d.Poll() || len(d.Used(balloonReports)) != 0 {
		t.Error("a stale report completed after reset")
	}
}

// stats is a driver's buffer of statistics: a record of each tag and
// value, in pairs.
func stats(pairs ...uint64) []byte {
	var b []byte
	for i := 0; i+1 < len(pairs); i += 2 {
		b = binary.LittleEndian.AppendUint16(b, uint16(pairs[i]))
		b = binary.LittleEndian.AppendUint64(b, pairs[i+1])
	}
	return b
}

// drive is a driver that gives what the host asks for as far as its 64
// pages from page 128 go, 16 at a time, and takes them back as the host
// asks for less, until the test ends. Without quiet it says that it has
// those 64 pages available, whenever the host asks.
func drive(t *testing.T, d *virtiotest.Driver, quiet ...bool) {
	done := make(chan struct{})
	driven := make(chan struct{})
	t.Cleanup(func() { close(done); <-driven })
	answers := len(quiet) == 0 || !quiet[0]
	available := stats(6, 64*balloonPage)
	if answers {
		d.Add(balloonStatsQ, [][]byte{available})
		d.Kick(balloonStatsQ)
	}
	go func() {
		defer close(driven)
		var held uint32
		for {
			select {
			case <-done:
				return
			case <-d.Woken:
			case <-time.After(5 * time.Millisecond):
			}
			d.Poll()
			d.Interrupt()
			if answers && len(d.Used(balloonStatsQ)) > 0 {
				d.Add(balloonStatsQ, [][]byte{available})
				d.Kick(balloonStatsQ)
			}
			target, _ := balloonConfig(d)
			switch {
			case target > held && held < 64:
				n := min(16, target-held, 64-held)
				d.Add(balloonInflate, [][]byte{pfns(128+held, n)})
				d.Kick(balloonInflate)
				d.Used(balloonInflate)
				held += n
			case target < held:
				n := held - target
				d.Add(balloonDeflate, [][]byte{pfns(128+target, n)})
				d.Kick(balloonDeflate)
				d.Used(balloonDeflate)
				held = target
			}
		}
	}()
}

// deflated waits until the guest has all of its memory again.
func deflated(t *testing.T, bal *balloon) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); bal.givenBytes() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the guest kept %d bytes after reclaim", bal.givenBytes())
		}
	}
}

// reclaim asks for what the guest has available, then lets it have its
// memory again; of a guest that does not say, for everything until it
// gives no more. Without a driver, there is nothing to ask.
func TestBalloonReclaim(t *testing.T) {
	var bal balloon
	if got := bal.reclaim(t.Context()); got != 0 {
		t.Fatalf("reclaim without a driver got %d bytes", got)
	}
	for _, quiet := range []bool{false, true} {
		var bal balloon
		d := virtiotest.New(t, &bal, 1<<20)
		bal.attach(d.Mem, host.Discard)
		drive(t, d, quiet)

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		start := time.Now()
		got := bal.reclaim(ctx)
		took := time.Since(start)
		if got != 64*balloonPage {
			t.Fatalf("quiet %v: reclaim got %d bytes, want %d", quiet, got, 64*balloonPage)
		}
		if ctx.Err() != nil {
			t.Fatalf("quiet %v: reclaim did not settle", quiet)
		}
		cancel()
		// A guest that says what it has available is done once it gave
		// that, before reclaim would have settled.
		if !quiet && took >= 500*time.Millisecond {
			t.Errorf("reclaim of what the guest had available took %v", took)
		}
		deflated(t, &bal)
	}
}

// The driver keeps a buffer of statistics with the device. When the host
// asks, it gets the buffer back, and sends another with what is true now,
// which the host reads.
func TestBalloonStats(t *testing.T) {
	var bal balloon
	if _, err := bal.memoryStats(t.Context()); err != ErrNoStats {
		t.Fatalf("statistics without a driver: %v", err)
	}
	d := virtiotest.New(t, &bal, 1<<20)
	bal.attach(d.Mem, host.Discard)
	d.Add(balloonStatsQ, [][]byte{stats(6, 1, 4, 2)})
	if d.Kick(balloonStatsQ) {
		t.Fatal("the statistics' buffer came back at once")
	}

	got := make(chan MemoryStats, 1)
	go func() {
		s, err := bal.memoryStats(t.Context())
		if err != nil {
			t.Error(err)
		}
		got <- s
	}()
	<-d.Woken
	if !d.Poll() {
		t.Fatal("asking for statistics did not interrupt")
	}
	used := d.Used(balloonStatsQ)
	if len(used) != 1 || used[0].Len != 0 {
		t.Fatalf("returned %v, want the buffer of statistics", used)
	}
	// A tag that the host does not know counts for nothing, and neither
	// does a record that is cut short.
	b := stats(5, 1<<30, 4, 100<<20, 6, 600<<20, 7, 300<<20, 2, 7, 3, 70, 10, 1, 11, 2, 0, 3, 1, 4, 99, 9)
	d.Add(balloonStatsQ, [][]byte{append(b, 1, 2, 3)})
	d.Kick(balloonStatsQ)
	want := MemoryStats{Total: 1 << 30, Free: 100 << 20, Available: 600 << 20, Caches: 300 << 20,
		MajorFaults: 7, Faults: 70, OOMKills: 1, AllocStalls: 2, SwapIn: 3, SwapOut: 4}
	if s := <-got; s != want {
		t.Fatalf("statistics %+v, want %+v", s, want)
	}

	// The driver lets go of the device while the host waits.
	waited := make(chan error, 1)
	go func() {
		_, err := bal.memoryStats(t.Context())
		waited <- err
	}()
	<-d.Woken
	bal.Stop()
	if err := <-waited; err != ErrNoStats {
		t.Fatalf("statistics from a driver that let go: %v", err)
	}
}

// A Monitor asks the guest that runs with it, and only that one.
func TestMonitor(t *testing.T) {
	var m Monitor
	if _, err := m.MemoryStats(t.Context()); err != ErrNoGuest {
		t.Fatalf("statistics without a guest: %v", err)
	}
	want := MemoryStats{Total: 1}
	if err := m.attach(func(context.Context) (MemoryStats, error) { return want, nil }); err != nil {
		t.Fatal(err)
	}
	if err := m.attach(func(context.Context) (MemoryStats, error) { return MemoryStats{}, nil }); err == nil {
		t.Fatal("a second guest took a monitor that another had")
	}
	if s, err := m.MemoryStats(t.Context()); err != nil || s != want {
		t.Fatalf("statistics %+v, %v", s, err)
	}
	m.detach()
	if _, err := m.MemoryStats(t.Context()); err != ErrNoGuest {
		t.Fatalf("statistics after the guest ended: %v", err)
	}
}

// The host reclaims a guest's memory when its own runs short, and only
// then.
func TestBalloonWatch(t *testing.T) {
	var short atomic.Bool
	got := make(chan int64, 1)
	memoryShort = short.Load
	reclaimed = func(given int64) { got <- given }
	t.Cleanup(func() { memoryShort, reclaimed = host.MemoryShort, func(int64) {} })

	var bal balloon
	d := virtiotest.New(t, &bal, 1<<20)
	bal.attach(d.Mem, host.Discard)
	drive(t, d)
	ctx, cancel := context.WithCancel(t.Context())
	watched := make(chan struct{})
	defer func() { cancel(); <-watched }()
	go func() { defer close(watched); bal.watch(ctx) }()

	select {
	case <-got:
		t.Fatal("the host reclaimed while it had memory enough")
	case <-time.After(pressurePoll + pressurePoll/2):
	}
	short.Store(true)
	select {
	case given := <-got:
		if given != 64*balloonPage {
			t.Fatalf("the guest gave %d bytes, want %d", given, 64*balloonPage)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the host did not reclaim when its memory ran short")
	}
	deflated(t, &bal)
	// Once it has, it leaves the guest alone for a while.
	select {
	case <-got:
		t.Fatal("the host reclaimed again at once")
	case <-time.After(pressurePoll + pressurePoll/2):
	}
}

// The entropy device fills each buffer that the driver has for it.
func TestEntropy(t *testing.T) {
	d := virtiotest.New(t, &entropy{}, 1<<20)
	r := d.Add(0, nil, 64, 100)
	if !d.Kick(0) {
		t.Fatal("entropy did not interrupt")
	}
	used := d.Used(0)
	if len(used) != 1 || used[0].Head != r.Head || used[0].Len != 164 {
		t.Fatalf("returned %v, want 164 bytes of chain %d", used, r.Head)
	}
	for _, b := range r.In {
		if bytes.Equal(b, make([]byte, len(b))) {
			t.Fatal("a buffer is still zero")
		}
	}
}
