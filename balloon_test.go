//go:build arm64 || amd64

package roomette

import (
	"bytes"
	"context"
	"encoding/binary"
	"runtime"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/virtio/virtiotest"
)

func TestBalloonDiscardsWholeHostPages(t *testing.T) {
	const width = 4
	const hostBytes = width * balloonPage
	const pages = 256
	b := balloon{mem: make([]byte, pages*balloonPage), held: make([]uint64, pages/64)}
	discards := 0
	discard := func(mem []byte) {
		t.Helper()
		if len(mem) < hostBytes {
			return // the host cannot discard a partial page
		}
		if len(mem) != hostBytes || &mem[0] != &b.mem[hostBytes] {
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
	var bal Balloon
	d := virtiotest.New(t, &bal.dev, 1<<20)
	bal.dev.attach(d.Mem, host.Discard)
	if want := uint64(balloonDeflateOnOOM | balloonReporting); d.Features&0xffffff != want {
		t.Fatalf("features %#x, want %#x", d.Features, want)
	}

	generation := d.Generation()
	bal.Ask(64 << 10)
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
	if got := bal.Given(); got != 64<<10 {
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
	if got := bal.Given(); got != 32<<10 {
		t.Fatalf("given %d after deflating, want %d", got, 32<<10)
	}
	// Page numbers beyond the memory are not the host's to give back, nor
	// is the last number there is, after which there is none. They count
	// for nothing.
	d.Add(balloonInflate, [][]byte{pfns(1<<20, 4)})
	d.Add(balloonInflate, [][]byte{pfns(1<<32-2, 2)})
	d.Kick(balloonInflate)
	if got := bal.Given(); got != 32<<10 {
		t.Fatalf("given %d, want %d", got, 32<<10)
	}
	// A page counts once, however often the guest names it, and one that
	// it did not give is not taken back.
	d.Add(balloonInflate, [][]byte{pfns(108, 2), pfns(108, 2), pfns(110, 6)})
	d.Add(balloonDeflate, [][]byte{pfns(200, 8)})
	d.Kick(balloonInflate)
	d.Kick(balloonDeflate)
	if got := bal.Given(); got != 32<<10 {
		t.Fatalf("given %d, want %d", got, 32<<10)
	}
	// Another guest's memory is not this balloon's while it has one.
	if bal.dev.attach(make([]byte, balloonPage), host.Discard) {
		t.Fatal("a balloon took the memory of a second guest")
	}
}

// One request may name any page numbers and any number of them, in buffers
// that are the same memory over and over: the host keeps no more of them
// than a batch, and counts no page that the guest does not have.
func TestBalloonManyPageNumbers(t *testing.T) {
	var bal Balloon
	const size = 4 << 20
	d := virtiotest.New(t, &bal.dev, size)
	bal.dev.attach(d.Mem, host.Discard)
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
	if held := cap(bal.dev.pages); held > balloonBatch {
		t.Errorf("the host kept %d page numbers of one request", held)
	}
	// 1024 page numbers are read, as many as the guest has pages, and
	// half of them are pages of the guest.
	if got := bal.Given(); got != 512*balloonPage {
		t.Errorf("given %d, want %d", got, 512*balloonPage)
	}
}

// A guest that gives a page now and then does not keep Reclaim.
func TestBalloonReclaimSettles(t *testing.T) {
	var bal Balloon
	d := virtiotest.New(t, &bal.dev, 1<<20)
	bal.dev.attach(d.Mem, host.Discard)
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
	if _, err := bal.Reclaim(ctx); err != nil {
		t.Errorf("Reclaim did not settle: %v", err)
	}
}

// A report is the free memory itself, which comes back to the guest with
// the chain.
func TestBalloonReports(t *testing.T) {
	var bal Balloon
	d := virtiotest.New(t, &bal.dev, 1<<20)
	bal.dev.attach(d.Mem, host.Discard)
	r := d.Add(balloonReports, nil, 3*balloonPage)
	for i := range r.In[0] {
		r.In[0][i] = 1
	}
	if !d.Kick(balloonReports) {
		t.Fatal("a report did not interrupt")
	}
	if used := d.Used(balloonReports); len(used) != 1 || used[0].Head != r.Head {
		t.Fatalf("returned %v, want the report", used)
	}
	if bal.Given() != 0 {
		t.Fatal("reported memory counts as given")
	}
}

// Reclaim asks for everything until the guest gives no more, then lets it
// have its memory again.
func TestBalloonReclaim(t *testing.T) {
	var bal Balloon
	if _, err := bal.Reclaim(t.Context()); err == nil {
		t.Fatal("Reclaim without a driver did not fail")
	}
	d := virtiotest.New(t, &bal.dev, 1<<20)
	bal.dev.attach(d.Mem, host.Discard)

	// The driver gives what is asked as far as its 64 pages from page 128
	// go, 16 at a time, and takes them back as the host asks for less.
	done := make(chan struct{})
	driven := make(chan struct{})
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
	defer func() { close(done); <-driven }()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got, err := bal.Reclaim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got != 64*balloonPage {
		t.Fatalf("Reclaim got %d bytes, want %d", got, 64*balloonPage)
	}
	for deadline := time.Now().Add(5 * time.Second); bal.Given() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the guest kept %d bytes after Reclaim", bal.Given())
		}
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
